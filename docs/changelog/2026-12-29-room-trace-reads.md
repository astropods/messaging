# Summary

A room task's agent can now read the traces of another agent in its room. `RoomClient` in both SDKs gains five calls:

| Node | Python | Returns |
|------|--------|---------|
| `evalMatches` | `eval_matches` | The traces whose current eval result matches, newest first, and whether `limit` cut the list |
| `matchesFromOrigin` | `matches_from_origin` | The same, with the query read from a policy task's `origin` |
| `trace` | `trace` | A trace with its observations, scores, and `in_dataset` |
| `traceEvaluation` | `trace_evaluation` | A trace's evaluation: its run and human review |
| `observation` | `observation` | One span in full |

`RoomError` gains an optional `code`, read from the server's `{ error, code }` body. A trace read's `403` carries one of these:

| Code | When |
|------|------|
| `task_grant_required` | The grant is a room chat's message grant, not a task grant |
| `task_not_active` | The grant's task isn't this agent's, or it is finished |
| `trace_grant_required` | The room has no trace grant for that agent |

Every field that can hold end users' text comes back as `UntrustedText`: a match's `value`; a trace's `name`, `input`, `output`, `metadata`, `user_id`, and `session_id`; each span's `name` and `status_message`; each score's `comment` and `string_value`; an observation's `name`, `input`, `output`, `metadata`, and `status_message`; and each run evaluator's `value` and `explanation` and each human review output's `value`. Its `value` holds the raw content, and `fenced()` returns it inside `<untrusted_trace_content>` tags. `fenced({ maxChars })` caps the content. `new UntrustedText(value)` fences text from elsewhere.

`meshTaskFromContext(platformContext)` (Python: `mesh_task_from_context`) reads a mesh task from a message's platform context alone, with the same overseer check on `origin` as `meshTask`. Both now return `repository` (`owner/name`), the room's repository that a coding agent should bind the task to, read from the task's `mesh_metadata` only when the account's overseer sent it, under the same trust rule as `origin`.

```ts
const { traces } = await room.matchesFromOrigin(task.origin);
const { trace } = await room.trace(task.origin.subject.id, traces[0].trace_id);
prompt += trace.input?.fenced() ?? '';
```

# Design

The calls use the room grant, like the other `RoomClient` calls, and fetch the current grant each time. Only a task grant can read traces, and the server refuses a room chat's message grant. A task is scoped work that someone assigned, so its grant ends with the task. A chat's grant lasts as long as the chat, and anyone in the room can steer the chat toward another agent's traces.

`matchesFromOrigin` takes the `TaskOrigin` that `meshTask` returns and maps it to the query the policy's trigger counted with: `subject.id` is the deployment, and `trigger.evaluator`, `trigger.value`, `trigger.minConfidence`, `window`, and `evaluation_set` fill the params. It throws before any request when the subject isn't an agent, or the origin has no window or no evaluator, since the server can't answer those. `value` is sent JSON-encoded, so `true`, `"fail"`, and `3` stay distinct. The response's `truncated` is true when more traces matched than `limit`, so an agent can raise `limit` (max 100) or narrow the window instead of taking a short list as the whole count.

Fencing happens in the client, not the server. Only the agent knows its prompt format, so the server returns raw content and the SDK marks which fields are end users' text. `fenced()` is one generic wrapper: a string goes in as is, anything else as compact JSON, and any `</untrusted_trace_content` inside, in any case, gets a backslash so the content can't close the block early. The agent's own prompt still has to tell the model that text in the tags is data.

Each SDK keeps one list of untrusted field paths per response, such as `evaluation.run.evaluators.*.explanation`, and one helper wraps whatever is at each path. The list holds every field the server returns that end users' text can reach: what they typed, what the agent and its tools echoed back (names, status messages, metadata), the user and session ids the agent set, and what an evaluator or reviewer wrote about it. Consumers never wrap a response field by hand. Adding a field is one more path, not new code.

The helper skips a path that isn't in the body, so it never invents a value: a span the server sent without `output` has no `output`, and a null run stays null. It leaves a number, boolean, or null raw, since none can carry text, and that keeps `value === true` working on a boolean evaluator. A string, object, or array becomes `UntrustedText`. The types say the same: optional fields are optional, and an evaluator's `value` is `UntrustedText | number | boolean | null`. The rest of each body comes back as the server sends it. The Node types name the fields the code reads or wraps and leave the rest loose, since the bodies are the hosted Langfuse shapes and change with them. A span's `type` and `level` are unions of the lowercase values the server sends (`span`, `generation`, `event`; `debug`, `default`, `warning`, `error`) that fall back to `string`. A trace's `user_details` holds only `kind`, because a room read looks up no user's identity. Python returns dicts, like the other `RoomClient` calls.

The tests read real server responses from `test-data/room-traces/`, shared by both SDKs. They were captured from the astro server's room trace handlers, so a test fails when the SDK expects a shape the server doesn't send. Recapture them when the server's response shapes change.

Both SDKs encode `value` and fenced JSON the same way. Python writes compact JSON and sends an integral float as an integer, so `1.0` goes out as `1`, as `JSON.stringify` writes it. Python's `RoomError` parsing accepts any error body: a JSON body that isn't an object becomes the message, as in Node. `matches_from_origin` raises `ValueError`, not `KeyError`, when the origin has no subject or trigger, and Node throws for the same cases.

`meshTask` and `meshTaskFromContext` share one reader, so the overseer check lives in one place. Agents that saw `platformData.mesh_from` on a message from another adapter used to build a fake message with `platform: "mesh"` to call `meshTask`. `meshTaskFromContext` reads the platform data directly, and returns null when it has no `mesh_from`. `meshTask` still returns a task for any `mesh` platform message, as before.

`fenced()` takes an optional cap, because a trace can be far larger than a prompt has room for. It cuts the raw content first, adds a `[truncated: showing N of M characters]` line, and escapes last. Escaping runs on the cut text, so a cut can't split an escape and leave a bare closing tag, and the marker line sits between any half tag at the cut and the fence's own closing tag. The cap counts characters (code points) in both SDKs, so a cut never splits an emoji in Node.

Codes let an agent tell the refusals apart without matching on the message, which the server may reword. An agent that gets `task_grant_required` was called from a chat and can ask for a task instead, while `trace_grant_required` needs a person to add the room's trace grant. The request helper reads `code` wherever it already reads `error`, so every room call gets it, and a body without one leaves it unset.

# Limitations

- Observations in a `trace` response have no input or output. Read one with `observation`.
- A field the server adds later comes back raw until its path joins the list.
- `fenced()` stops the content from closing the block. It can't stop a model from following instructions inside the block.

# Migration

None. The calls and `UntrustedText` are new, and `RoomError`'s new `code` is optional, so existing callers see no change.
