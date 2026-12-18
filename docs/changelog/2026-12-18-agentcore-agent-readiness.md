# Summary

The web chat can send to an AgentCore agent again. `GET /api/ready` reported `agent_connected: false` for every agent on the AgentCore transport (`AGENT_TRANSPORT=agentcore`), because readiness meant "an agent registered the shared gRPC stream", and an invoke-per-turn agent never opens one. The chat client polls that endpoint and keeps its composer locked until it reports true, so the chat UI never unlocked. Sends through the web API still reached the agent: only the readiness report was wrong.

# Design

Readiness now comes from the transport that carries the turn. `AgentInvoker` gains `Ready(ctx) bool`, and `AgentCoreTransport.AgentConnected` calls it with a 2-second bound, which matches the `adapter.AgentReadiness` signature. `main.go` wires that check into the web adapter when the AgentCore transport is selected, and the gRPC server's stream check otherwise.

| Backend | Ready when |
|---|---|
| `httpInvoker` (local, `AGENT_RUNTIME_ENDPOINT`) | `GET {endpoint}/ping` answers 200, the AgentCore contract's health route |
| `sigv4Invoker` (`ASTRO_DEPLOY_TARGET=aws`) | Always. AgentCore starts a session on invoke, and its data plane has no health call that does not start one |

The client stops polling once it reads `agent_connected: true`, so the local probe runs only while an agent is starting.

# Migration

None. The gRPC transport keeps its stream check unchanged.
