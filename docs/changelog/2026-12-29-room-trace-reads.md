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

The fields that can hold end users' text come back as `UntrustedText`: a trace's `input` and `output`, an observation's `input`, `output`, and `metadata`, and each run evaluator's `explanation`. Its `value` holds the raw content, and `fenced()` returns it inside `<untrusted_trace_content>` tags. `fenced({ maxChars })` caps the content. `new UntrustedText(value)` fences any other text.

```ts
const { traces } = await room.matchesFromOrigin(task.origin);
const { trace } = await room.trace(task.origin.subject.id, traces[0].trace_id);
prompt += trace.input.fenced();
```

# Design

The calls use the room grant, like the other `RoomClient` calls, and fetch the current grant each time. Only a task grant can read traces, and the server refuses a room chat's message grant. A task is scoped work that someone assigned, so its grant ends with the task. A chat's grant lasts as long as the chat, and anyone in the room can steer the chat toward another agent's traces.

`matchesFromOrigin` takes the `TaskOrigin` that `meshTask` returns and maps it to the query the policy's trigger counted with: `subject.id` is the deployment, and `trigger.evaluator`, `trigger.value`, `trigger.minConfidence`, `window`, and `evaluation_set` fill the params. It throws before any request when the subject isn't an agent, or the origin has no window or no evaluator, since the server can't answer those. `value` is sent JSON-encoded, so `true`, `"fail"`, and `3` stay distinct. The response's `truncated` is true when more traces matched than `limit`, so an agent can raise `limit` (max 100) or narrow the window instead of taking a short list as the whole count.

Fencing happens in the client, not the server. Only the agent knows its prompt format, so the server returns raw content and the SDK marks which fields are end users' text. `fenced()` is one generic wrapper: a string goes in as is, anything else as compact JSON, and any `</untrusted_trace_content` inside, in any case, gets a backslash so the content can't close the block early. The agent's own prompt still has to tell the model that text in the tags is data.

Each SDK keeps one list of untrusted field paths per response, such as `evaluation.run.evaluators.*.explanation`, and one helper wraps whatever is at each path. A path that isn't in the body is skipped, and a null run stays null. The list covers trace and observation `input` and `output`, which the contract names as end users' text, plus observation `metadata` and run evaluator explanations, which can quote end users. A human review holds only each evaluator's key and value, so it has nothing to wrap. Adding a field is one more path, not new code. The rest of each body comes back as the server sends it. `trace`, `observations`, and `scores` are loose records, since they're the hosted Langfuse bodies and change with them. Python returns dicts, like the other `RoomClient` calls.

`fenced()` takes an optional cap, because a trace can be far larger than a prompt has room for. It cuts the raw content first, adds a `[truncated: showing N of M characters]` line, and escapes last. Escaping runs on the cut text, so a cut can't split an escape and leave a bare closing tag, and the marker line sits between any half tag at the cut and the fence's own closing tag. The cap counts characters (code points) in both SDKs, so a cut never splits an emoji in Node.

Codes let an agent tell the refusals apart without matching on the message, which the server may reword. An agent that gets `task_grant_required` was called from a chat and can ask for a task instead, while `trace_grant_required` needs a person to add the room's trace grant. The request helper reads `code` wherever it already reads `error`, so every room call gets it, and a body without one leaves it unset.

# Limitations

- Observations in a `trace` response have no input or output. Read one with `observation`.
- Fields outside the list, such as a score's comment, come back raw. Wrap one in `UntrustedText` before it goes in a prompt.
- A run evaluator's `value` and a review's `outputs[].value` come back raw. They are usually a boolean, number, or label, but a string-valued evaluator can echo end users' text, so fence one with `UntrustedText` before it goes in a prompt.
- `fenced()` stops the content from closing the block. It can't stop a model from following instructions inside the block.

# Migration

None. The calls and `UntrustedText` are new, and `RoomError`'s new `code` is optional, so existing callers see no change.
