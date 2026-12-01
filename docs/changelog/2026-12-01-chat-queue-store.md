# Summary

The chat store can now hold user messages that wait for a conversation's running turn. A web chat user can send while the agent replies, and that message has to survive a page reload, a sidecar restart, and a turn that ends while the request is in flight. Holding the messages in memory would lose them in all three cases.

Nothing reads or writes the new table until the web adapter uses it.

# Design

A `queued_messages` table holds each waiting message with its lane, a per-conversation sequence number, the content, the attachments, the model pick, and the sender's identity at send time. `conversations.queue_paused` stops dispatch for one conversation.

| Rule | How the store enforces it |
|---|---|
| Steers run before queued messages | Two lanes. `ListQueued` and `PopQueued` order by lane (`steer` first), then by sequence number, then id. The sequence is time-based and above every waiting row, so a message restored after a failed dispatch still sorts ahead of one sent during that dispatch. |
| Bounded per conversation | `Enqueue` refuses past `MaxQueuedPerConversation` (10) with `ErrQueueFull`. The count and the insert run in one conversation-locked transaction. |
| One dispatch per message | `PopQueued` picks the row and deletes it with the same filter in one conversation-locked transaction, returning the row as deleted (`DELETE … RETURNING`). Remove, update and forward take no conversation lock, so re-applying the filter is what keeps a pop from returning a row they already changed, and two sidecars from both taking it. A pop for the next message skips forwarded steers, which only their own outcome takes, by id. `RestoreQueued` puts a popped message back in its place when its dispatch fails. |
| No edits to a message the agent holds | `forwarded` marks a steer the agent holds in its running turn. `RemoveQueued` and `UpdateQueued` change a row only when it is the caller's and not forwarded, in one statement, and return `ErrQueuedForwarded` for a held one. `SetQueuedForwarded` changes only a steer-lane row and reports whether it changed it, so a caller forwards a steer only once. `ClearForwarded` returns every forwarded row to waiting after a stop. |
| Nothing left in a deleted chat | `SoftDelete` drops the conversation's waiting messages in its transaction. `Enqueue` and `RestoreQueued` check under the same conversation lock that the chat exists and is not deleted, and return `ErrQueueConversationGone` otherwise. A restore skips the limit, since the message held its place before the pop. |

SQLite gets the table at startup and the column through `ensureColumn`. Postgres gets both in schema version 3. The tests run against both stores (`internal/store/chatstore/queue_test.go`; Postgres when `CHAT_TEST_DATABASE_URL` is set).

# Migration

None. Both stores migrate on startup.
