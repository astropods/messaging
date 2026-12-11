# Summary

Slack shows its Stop button only while an agent session is `processing`, and the adapter opened a session only for a mention. In a DM thread, such as a chat in the assistant pane, a user had no way to stop a run.

# Design

A DM message that is in a thread now opens the session before it is dispatched, the same way a mention does. The reply, an END with nothing to post, an error, or a press of Stop ends it, through the paths that already end a mention's session. If the message fails to reach the agent, the session is ended there too.

A top-level DM has no thread, so it has no session and no Stop button, as before. Channel handling is unchanged.

# Migration

None.
