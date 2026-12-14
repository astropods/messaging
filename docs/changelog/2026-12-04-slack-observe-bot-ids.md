# Summary

An agent that triages alerts missed the alerts. Monitoring tools post them to a channel as bots, and the adapter dropped every message with a `bot_id` before the observe-channel logic ran, so an agent could only see them by polling the channel's history.

Example: a CloudWatch app posts `ALARM: payments-latency` at the top of an observe channel. With `observe_bot_ids: ["B0CLOUDWATCH"]`, the agent gets the message as an observed message and can reply in its thread.

# Design

`observe_bot_ids` in `SLACK_CONFIG` lists bot ids (`B…`) or bot user ids (`U…`). A message from a listed bot is handled as observed when it is a top-level message in a channel in `observe_channel_ids`: it is forwarded as `EVENT_KIND_OBSERVED`, deduplicated, and threaded under itself. The `bot_message` subtype that incoming webhooks use is accepted for a listed bot, and the sender id falls back to the bot id because such a message has no user. The username is then the webhook's own display name (`username` on the event), because a bot id cannot be looked up like a user id.

Everything else a bot posts is dropped as before: other bots, a listed bot's thread replies, and its posts in a channel that is not observed. The adapter's own bot is never forwarded, even if listed, since the bot id and user id from `auth.test` are compared first.

# Migration

None. The setting is empty by default, and nothing changes until it is set. The Astropods deploy form needs a matching field before it can be set there (`apps/astro-server/internal/deployment/template.go` in `astropods/astro`).
