# Summary

An agent could not tell who sent a Slack message by email. `Message.user.email` exists in the proto, but the Slack adapter never set it. An agent that files tickets on a sender's behalf, such as Capcom's Jira reporter attribution, therefore filed every ticket under its service account. Reported in astropods/capcom#14.

The Slack adapter now fills `Message.user.email` from the same `users.info` call that names the sender.

# Design

`slackDirectory` caches a `slackUser` (name and email) per Slack user id, in place of the name alone. `dispatch` fills `user.username` and `user.email` from it, each only when the event left that field empty.

| Case | Behavior |
|---|---|
| App has `users:read.email` | `user.email` is the sender's Slack profile email |
| App lacks `users:read.email` | Slack omits `profile.email`, so `user.email` stays empty. The name still resolves with `users:read` |
| Event already carries a username (slash command, reaction) | The username is kept. One `users.info` call per user per pod fetches the email, which the event never carries |
| Authz denies or fails | No lookup, as before |

The email reaches every agent that receives the message, the same as the name. A workspace that does not want agents to see emails leaves `users:read.email` off the Slack app.

The README's Slack setup now lists `users:read`, `channels:read` and `users:read.email` as the scopes behind the sender's name, channel names and the sender's email.

# Migration

To send the email, add the `users:read.email` bot scope to the Slack app and reinstall it. Without the scope, nothing changes.
