# Summary

A room task's agent can now read the traces of another agent in its room. `RoomClient` in both SDKs gains five calls:

| Node | Python | Returns |
|------|--------|---------|
| `evalMatches` | `eval_matches` | The traces whose current eval result matches, newest first |
| `matchesFromOrigin` | `matches_from_origin` | The same, with the query read from a policy task's `origin` |
| `trace` | `trace` | A trace with its observations, scores, and `in_dataset` |
| `traceEvaluation` | `trace_evaluation` | A trace's evaluation: its run and human review |
| `observation` | `observation` | One span in full |

A trace's and an observation's `input` and `output` come back as `UntrustedText`. Its `value` holds the raw content, and `fenced()` returns it inside `<untrusted_trace_content>` tags.

```ts
const { traces } = await room.matchesFromOrigin(task.origin);
const { trace } = await room.trace(task.origin.subject.id, traces[0].trace_id);
prompt += trace.input.fenced();
```

# Design

The calls use the room grant, like the other `RoomClient` calls, and fetch the current grant each time. Only a task grant can read traces, and the server refuses a room chat's message grant. A task is scoped work that someone assigned, so its grant ends with the task. A chat's grant lasts as long as the chat, and anyone in the room can steer the chat toward another agent's traces.

`matchesFromOrigin` takes the `TaskOrigin` that `meshTask` returns and maps it to the query the policy's trigger counted with: `subject.id` is the deployment, and `trigger.evaluator`, `trigger.value`, `trigger.minConfidence`, `window`, and `evaluation_set` fill the params. It throws before any request when the subject isn't an agent, or the origin has no window or no evaluator, since the server can't answer those. `value` is sent JSON-encoded, so `true`, `"fail"`, and `3` stay distinct.

Fencing happens in the client, not the server. Only the agent knows its prompt format, so the server returns raw content and the SDK marks which fields are end users' text. `fenced()` is one generic wrapper: a string goes in as is, anything else as compact JSON, and any `</untrusted_trace_content` inside, in any case, gets a backslash so the content can't close the block early. The agent's own prompt still has to tell the model that text in the tags is data.

The SDK wraps `input` and `output` on the trace and on an observation, the only fields the contract names as end users' text. It leaves the rest of each body as the server sends it. `trace`, `observations`, and `scores` are loose records, since they're the hosted Langfuse bodies and change with them. Python returns dicts, like the other `RoomClient` calls.

# Limitations

- Observations in a `trace` response have no input or output. Read one with `observation`.
- Only `input` and `output` are wrapped. An observation's `metadata` and an evaluator's `explanation` can quote end users' text too, so fence them yourself before they go in a prompt.
- `fenced()` stops the content from closing the block. It can't stop a model from following instructions inside the block.

# Migration

None. The calls and `UntrustedText` are new.
