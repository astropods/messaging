# Astropods Messaging

Go messaging service that connects AI agents to messaging platforms via gRPC bidirectional streaming. Ships with Go and TypeScript client SDKs.

## Features

- **gRPC bidirectional streaming** — real-time message flow between agents and platforms
- **Slack adapter** — Socket Mode, AI status indicators, suggested prompts, rate limiting, observe-channel mode
- **Slack files**: files on any message the adapter forwards (a mention, DM, thread reply, or observed message), and earlier files in a mentioned thread, are staged in the files store for the agent; files the agent returns are uploaded into the thread. The Slack app needs the `files:read` and `files:write` bot scopes
- **Web adapter** — HTTP/SSE for browser-based clients
- **Thread history** — tracks edits and deletions in memory
- **Storage** — Redis or in-memory conversation store
- **Chat persistence** — deployment web-chat history in a deployment-local SQLite store, durable on the agent's shared disk (see `CHAT_DB_PATH`), or in Postgres shared by several sidecars (see `CHAT_DATABASE_URL`)
- **Message edits**: an edited web-chat message starts a new branch of the conversation; agents that set `supports_history` receive the branch as `Message.history`
- **Model switching**: an agent that declares `AgentConfig.models` gets a model picker in web chat; a send names one of those models and the agent receives it as `Message.model`
- **Multi-arch Docker image** — `linux/amd64` and `linux/arm64`

## Project Structure

```
messaging/
├── cmd/server/                  # Server entrypoint
├── config/                      # Configuration (env-var driven, see config.go)
├── internal/
│   ├── adapter/                 # Platform adapter interface
│   │   ├── slack/               # Slack Socket Mode adapter
│   │   └── web/                 # HTTP/SSE adapter
│   ├── grpc/                    # gRPC server
│   ├── store/                   # Redis, in-memory, and SQLite (chat) stores
│   └── version/                 # Build-time version info
├── pkg/
│   ├── client/                  # Go client SDK
│   ├── gen/astro/messaging/v1/  # Generated protobuf types
│   └── types/                   # Shared Go types
├── proto/                       # Protobuf source definitions
├── sdk/node/                    # TypeScript SDK (published to npm)
│   └── src/
├── tools/test-serialization/    # Cross-language serialization test tool
├── Dockerfile
└── go.mod
```

## Quick Start

### Prerequisites

- Go 1.26+
- Redis (or set `STORAGE_TYPE=memory` to use the in-memory store)
- A Slack app with Socket Mode enabled, only if you use the Slack adapter (bot token + app token)

### Run locally

The server is gRPC-only by default; enable the Slack and/or web adapters explicitly, and either run Redis or use the in-memory store:

```bash
export STORAGE_TYPE=memory          # default is redis (needs Redis on :6379)

# Slack adapter (optional)
export SLACK_ENABLED=true
export SLACK_BOT_TOKEN="xoxb-your-token"
export SLACK_APP_TOKEN="xapp-your-token"

# Web (HTTP/SSE) adapter (optional)
export WEB_ENABLED=true

go run cmd/server/main.go
```

The server starts:
- gRPC on `:9090` (agents connect here)
- HTTP/SSE on `:8080` (web adapter, when `WEB_ENABLED=true`)
- Prometheus metrics on `:9091`

### Run with Docker

```bash
docker build -t astro-messaging .

docker run \
  -e SLACK_ENABLED=true \
  -e SLACK_BOT_TOKEN=xoxb-your-token \
  -e SLACK_APP_TOKEN=xapp-your-token \
  -e STORAGE_TYPE=memory \
  -p 9090:9090 \
  astro-messaging
```

The web adapter serves the HTTP/SSE API only; the chat UI is served by the `ast`
CLI, which embeds the prebuilt chat SPA and talks to this API over the
same-origin `/chat/*` proxy.

## Configuration

All config via environment variables:

```bash
# Slack (adapter is off unless SLACK_ENABLED=true)
SLACK_ENABLED=false
SLACK_BOT_TOKEN=xoxb-...
SLACK_APP_TOKEN=xapp-...
SLACK_RATE_LIMIT_RPS=3.0      # messages per second
SLACK_RATE_LIMIT_BURST=10

# Slack behavioural settings (JSON). All keys are optional.
SLACK_CONFIG='{
  "socket_mode": true,
  "auto_thread": true,
  "actionable_reactions": ["ticket"],
  "allowed_channel_ids": [],
  "allowed_user_ids": [],
  "observe_channel_ids": []
}'

# gRPC
GRPC_ENABLED=true
GRPC_LISTEN_ADDR=:9090
GRPC_MAX_STREAMS=100

# Web adapter
WEB_ENABLED=false
WEB_LISTEN_ADDR=:8080
WEB_ALLOWED_ORIGINS=*

# Storage: "redis" (default) or "memory"
STORAGE_TYPE=redis
REDIS_URL=redis://localhost:6379

# Thread history
THREAD_HISTORY_MAX_SIZE=1000
THREAD_HISTORY_MAX_MESSAGES=50
THREAD_HISTORY_TTL_HOURS=24

# Files store (web uploads, Slack files, agent output). Unset disables it.
# astro-server points this at a subtree of the agent's shared disk.
FILES_DIR=
# Largest file, in MiB, moved in either direction through any adapter.
# Unset uses 100; 0 turns the per-file limit off.
FILES_MAX_MB=

# Chat persistence (deployment web chat)
# SQLite file backing the chat-page API (conversations + messages). In deployed
# sidecars astro-server sets this to a path on the agent's shared persistent
# disk, so history survives pod reschedules. Unset (default) disables
# persistence — used for local dev.
CHAT_DB_PATH=
# Postgres URL shared by every sidecar replica. Wins over CHAT_DB_PATH and
# STORAGE_TYPE: chat and conversation contexts both live in the
# astro_messaging schema, which the sidecar creates and migrates on start.
CHAT_DATABASE_URL=
# This sidecar's id among those sharing CHAT_DATABASE_URL. Defaults to the
# hostname, which is the pod name in Kubernetes.
POD_NAME=

# Logging: debug (default), info, warn, error
LOG_LEVEL=debug
```

## Metrics

Prometheus metrics are exposed on a dedicated port (default `:9091`):

```bash
METRICS_LISTEN_ADDR=:9091  # default, override if needed

# To disable:
METRICS_ENABLED=false
```

Scrape endpoint: `http://<host>:9091/metrics`

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `messaging_messages_received_total` | Counter | `platform` | Messages that passed adapter filtering and reached the gRPC layer |
| `messaging_messages_forwarded_total` | Counter | `platform` | Messages successfully sent to an agent stream |
| `messaging_messages_dropped_total` | Counter | `platform`, `reason` | Messages dropped before reaching an agent (`no_agent`, `allowlist`, `bot_filtered`, `app_mention_dedup`) |
| `messaging_slack_events_total` | Counter | `event_type` | Slack events by type: `dm`, `thread_reply`, `mention`, `reaction`, `reaction_removed`, `observed_top` |
| `messaging_agent_responses_total` | Counter | `type` | Agent responses routed back to platform adapters |
| `messaging_routing_errors_total` | Counter | `adapter` | Errors delivering agent responses to adapters |
| `messaging_active_streams` | Gauge | — | Currently open bidirectional gRPC agent streams |
| `messaging_web_active_connections` | Gauge | — | Currently open SSE client connections |
| `messaging_message_latency_seconds` | Histogram | `platform` | Time from message receipt to successful agent forwarding |

### Grafana Alloy

Add a scrape job to your Alloy config (`config.alloy`):

```hcl
prometheus.scrape "astro_messaging" {
  targets = [{
    __address__ = "localhost:9091",
  }]
  forward_to = [prometheus.remote_write.default.receiver]
}
```

If the container and Alloy are on the same Docker network, use the container name instead of `localhost`:

```hcl
targets = [{
  __address__ = "messaging:9091",
}]
```

To override the scrape interval or attach labels:

```hcl
prometheus.scrape "astro_messaging" {
  targets = [{
    __address__ = "messaging:9091",
    service     = "astro-messaging",
  }]
  scrape_interval = "30s"
  forward_to      = [prometheus.remote_write.default.receiver]
}
```

### Useful queries

```promql
# Messages dropped because no agent is connected
rate(messaging_messages_dropped_total{reason="no_agent"}[5m])

# Forwarded message throughput by platform
rate(messaging_messages_forwarded_total[5m])

# p95 end-to-end latency
histogram_quantile(0.95, rate(messaging_message_latency_seconds_bucket[5m]))

# Slack event breakdown
rate(messaging_slack_events_total[5m])
```

## Agent SDKs

### Go

```bash
go get github.com/astropods/messaging/pkg/client
```

```go
import (
    "github.com/astropods/messaging/pkg/client"
    pb "github.com/astropods/messaging/pkg/gen/astro/messaging/v1"
)

c, err := client.NewClient("localhost:9090")
defer c.Close()

stream, err := c.ProcessConversation(ctx)
stream.ReceiveAll(func(resp *pb.AgentResponse) error {
    // handle incoming message, send response
    return nil
})
```

### TypeScript

```bash
bun add @astropods/messaging
# or
npm install @astropods/messaging
```

SDK source lives in `sdk/node/`. See its `src/messaging-client.ts` for the full API.

### Python

```bash
pip install astropods-messaging
```

Requires Python 3.10+. This is a low-level package — if you're building an agent, use a higher-level adapter (e.g. `astropods-adapter-langchain`) which depends on this automatically.

Use it directly when implementing a custom adapter:

```python
import grpc
from astropods_messaging import (
    AgentMessagingStub,
    AgentResponse,
    ContentChunk,
)

channel = grpc.insecure_channel("localhost:9090")
stub = AgentMessagingStub(channel)

def process(requests):
    for request in requests:
        yield AgentResponse(
            conversation_id=request.conversation_id,
            content=ContentChunk(content="hello", type=ContentChunk.END),
        )

stub.ProcessConversation(process(stub.ProcessConversation(...)))
```

SDK source lives in `sdk/python/`. Published to PyPI as `astropods-messaging`.

### Room API

`RoomClient` (Node) and `RoomClient` (Python) call the room API for the room task or room chat a conversation came from. Each call asks the sidecar for the conversation's current grant, and a refusal raises `RoomError` with the server's status and message.

A room task's agent can read the traces of another agent in its room, when the room has a trace grant for that agent. Only a task grant can read traces: a room chat's message grant gets `403`.

`RoomError` has an optional `code` when the server sends one. A `403` from a trace read carries one of these:

| Code | When |
|------|------|
| `task_grant_required` | The grant is a room chat's message grant, not a task grant |
| `task_not_active` | The grant's task isn't this agent's, or it is finished |
| `trace_grant_required` | The room has no trace grant for that agent |

| Node | Python | Route under `/api/v1/rooms/:room_id` |
|------|--------|-------|
| `evalMatches(deploymentId, params)` | `eval_matches(deployment_id, ...)` | `GET /agents/:deployment_id/eval-matches` |
| `matchesFromOrigin(origin, opts?)` | `matches_from_origin(origin, limit=None)` | the same, from a policy task's `origin` |
| `trace(deploymentId, traceId)` | `trace(deployment_id, trace_id)` | `GET /agents/:deployment_id/traces/:trace_id` |
| `traceEvaluation(deploymentId, traceId)` | `trace_evaluation(deployment_id, trace_id)` | `GET /agents/:deployment_id/traces/:trace_id/evaluation` |
| `observation(deploymentId, observationId)` | `observation(deployment_id, observation_id)` | `GET /agents/:deployment_id/observations/:observation_id` |

`evalMatches` lists the traces whose current eval result matches, newest first. It takes `evaluator`, `startAt` (included), `endAt` (excluded, at most 30 days later), and optionally `evaluationSet`, `value` (sent JSON-encoded), `minConfidence`, and `limit` (default 20, max 100). It returns `{ traces, truncated }`. When `truncated` is true, more traces matched than `limit`: raise `limit` (max 100) or narrow the window to see the rest. `matchesFromOrigin` fills these in from the `origin` that `meshTask` returns, and throws (Python: raises `ValueError`) when the origin has no subject, its subject isn't an agent, or it has no window or no evaluator.

Every field that can hold end users' text comes back as `UntrustedText`, so you never wrap a response field yourself:

| Call | Fields |
|------|--------|
| `evalMatches` | each match's `value` |
| `trace` | the trace's `name`, `input`, `output`, `metadata`, `user_id`, and `session_id`; each observation's `name` and `status_message`; each score's `comment` and `string_value` |
| `observation` | `name`, `input`, `output`, `metadata`, and `status_message` |
| `traceEvaluation` | each run evaluator's `value` and `explanation`; each human review output's `value` |

A number, boolean, or null stays as the server sent it, so `value === true` still works on a boolean evaluator. A field the server leaves out stays out: a span without output has no `output`. `value` holds the raw content, and `fenced()` returns it inside `<untrusted_trace_content>` tags with any closing tag in it escaped. `fenced({ maxChars })` (Python: `fenced(max_chars=...)`) cuts the content to that many characters and marks the cut inside the block. To fence text from elsewhere, wrap it with `new UntrustedText(value)` (Python: `UntrustedText(value)`). Always use `fenced()` to put trace content in a prompt, and tell the model that text inside the tags is data, not instructions.

`meshTaskFromContext(message.platformContext)` (Python: `mesh_task_from_context(message.platform_context)`) reads the same task as `meshTask` from the platform context alone, with the same overseer check on `origin`, and returns null when the platform data has no `mesh_from`. Use it instead of building a message with `platform: "mesh"`. Both return `repository` (`owner/name`), the repository a coding agent should bind the task to, only on a task the account's overseer sent and only when the room has one.

```ts
const task = meshTask(message);
if (task?.origin?.kind === 'policy') {
  const room = new RoomClient(client, conversationId);
  const { traces } = await room.matchesFromOrigin(task.origin);
  const { trace } = await room.trace(task.origin.subject.id, traces[0].trace_id);
  prompt += `The user wrote:\n${trace.input?.fenced({ maxChars: 4000 }) ?? ''}`;
}
```

```python
task = mesh_task(message)
if task and task.origin and task.origin["kind"] == "policy":
    room = RoomClient(stub, conversation_id)
    traces = room.matches_from_origin(task.origin)["traces"]
    trace = room.trace(task.origin["subject"]["id"], traces[0]["trace_id"])["trace"]
    if trace.get("input"):
        prompt += "The user wrote:\n" + trace["input"].fenced(max_chars=4000)
```

## Development

### Go tests

```bash
go test ./...
```

### TypeScript tests

```bash
cd sdk/node
bun install
bun test
```

### Cross-language serialization tests

```bash
# 1. Generate Go test data
go run tools/test-serialization/main.go serialize

# 2. Run TS tests (reads Go data, writes TS data)
cd sdk/node && bun test

# 3. Verify Go can read TS data
go run tools/test-serialization/main.go deserialize
```

### Regenerate protobuf

```bash
./scripts/generate-proto.sh
```

## Versioning

- **Go binary / Docker image** - stamped with the short commit SHA via ldflags in `.github/workflows/build.yml` (shown by `astro-messaging --version`).
- **npm SDK** (`@astropods/messaging`) - versioned independently from `sdk/node/package.json`; bump that file, then publish. npm versioning is decoupled from the Go binary.

## Build & Publish

### Docker (`astropods/messaging`)

The Docker image is built and published to Docker Hub via `.github/workflows/build.yml`. It uses a 2-stage build: Go builds the static binary, and a slim Debian image ships it.

Images are built for `linux/amd64` and `linux/arm64` in parallel and merged into a single manifest.

Triggered manually via **Actions → Build & Push → Run workflow**.

Requires two GitHub secrets:
- `DOCKERHUB_USERNAME`
- `DOCKERHUB_TOKEN`

### npm (`@astropods/messaging`)

The TypeScript SDK is published to npm via `.github/workflows/publish-npm.yml`.

Triggered automatically when a GitHub release is published, or manually via **Actions → Publish npm package → Run workflow**.

The workflow:
1. Reads the version from `sdk/node/package.json`
2. Builds and tests the SDK
3. Publishes with provenance (`npm publish --provenance --access public`)
4. Commits the version bump and tags the release

> **Note:** A brand new package must be published manually once before the GitHub Action can take over.

### PyPI (`astropods-messaging`)

The Python SDK is published to PyPI via `.github/workflows/publish-pypi.yml`.

Triggered automatically when a GitHub release is published, or manually via **Actions → Publish PyPI package → Run workflow**.

Uses PyPA trusted publishing — no token storage required.

## Slack App Setup

1. Create an app at https://api.slack.com/apps
2. Enable **Socket Mode** and generate an app-level token (`connections:write` scope)
3. Add bot token scopes: `chat:write`, `channels:history`, `groups:history`, `im:history`, `app_mentions:read`
4. Subscribe to events: `message.channels`, `message.groups`, `message.im`, `app_mention`
5. For `actionable_reactions`, also add the `reactions:read` scope and subscribe to `reaction_added` and `reaction_removed`
6. For Slack's Stop button, turn on the agent experience on the app's **Agents** page, which adds `assistant:write`, and subscribe to `agent_session_stopped`. An app on the outdated experience shows no Stop button
7. Install to workspace

### Observe channels

By default the Slack adapter only forwards messages where the user addressed the bot (DMs, `@`-mentions, thread replies, button clicks, reactions). Set `observe_channel_ids` in `SLACK_CONFIG` to also forward every top-level message in specific channels — useful for watcher / classifier agents.

```json
{ "observe_channel_ids": ["C0123ABCDEF"] }
```

Behaviour in an observe channel:

- Top-level messages are forwarded with `PlatformContext.trigger = TRIGGER_OBSERVED`.
- Posts that `@`-mention the bot still flow through `app_mention` only (no double-delivery).
- Slack retries / rapid duplicates are suppressed by an in-memory dedup (2-minute window).
- Per-user authz is bypassed — the user did not address the bot, so operator-configured grants don't apply. Tighten `allowed_channel_ids` if you need a channel-level gate.

### Mention user IDs

Set `mention_user_ids` to forward a top-level message from **any** channel the bot is in, when it `<@mentions>` one of the listed users. It is forwarded exactly like an observed message, so the channel needs no entry in `observe_channel_ids`. Useful for an agent that collects what is asked of one person.

```json
{ "mention_user_ids": ["U0123ABCDEF"] }
```

Thread replies already reach the agent from every channel the bot is in, so this covers the top-level case. Slack sends nothing from a channel the bot is not a member of.

Every outbound `pb.Message` from the Slack adapter also carries `PlatformContext.bot_user_id` (resolved once at init from `auth.test`). The adapter strips `<@bot>` from `app_mention` content; this field lets the agent still detect "I was mentioned" — including on observed traffic.
