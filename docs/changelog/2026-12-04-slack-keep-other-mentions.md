# Summary

An agent mentioned in Slack now sees the other people the message names. `handleAppMention` used to strip every `<@U…>` from the rendered message, not just the bot's own, so "@bot assign #1777 to @ada" reached the agent as "assign #1777 to". A pasted table whose column is user mentions lost that column the same way.

# Design

`stripMentions(text, botUserID)` removes only `<@botUserID>`, the mention that summoned the agent, using the bot user ID that `auth.test` resolves at init. Every other mention stays in the `<@U…>` wire form, which agents already receive for DMs and thread replies.

When the bot user ID is unknown, as when `auth.test` failed at init, `stripMentions` can't tell the bot's mention apart and removes every mention, as before.

This changes what agents receive for every @-mention: a message that names someone now carries their `<@U…>`. An agent that treated the stripped text as free of names will now see them.
