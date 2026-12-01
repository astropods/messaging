# Summary

The protocol can now carry a user message into an agent's running turn. Chat clients let a user steer a reply while it streams, and the agent has to receive that message before its next model call. Before this change, the only way in was a new turn after the current one ended.

Nothing changes for an agent that does not opt in. The sidecar never sends a steer to an agent whose config leaves `supports_steering` unset.

# Design

| Message | Direction | Purpose |
|---|---|---|
| `AgentConfig.supports_steering` (field 7) | agent to sidecar | The agent accepts steers during a turn. |
| `PlatformFeedback.steer` (`SteerMessage`, field 13) | sidecar to agent | `message_id` and `content` of a user message for the running turn. It rides the existing feedback channel, so no new RPC is needed. |
| `AgentResponse.steer_outcome` (`SteerOutcome`, field 16) | agent to sidecar | Whether the message joined the turn. `delivered` is true when the agent added it before a model call. `reason` explains a refusal, for example `finished` when the turn had no model call left. |

The sidecar runs an undelivered message as the next turn, so an agent can refuse a steer at any point without losing the message.

The gRPC metrics label the two new payloads `steer` and `steer_outcome`.

# Migration

Both SDKs move to 0.5.0 with the new messages. Agents need no change. An adapter opts in by setting `supports_steering` and answering every `SteerMessage` with a `SteerOutcome`.
