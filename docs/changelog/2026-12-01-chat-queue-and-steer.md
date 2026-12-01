# Summary

A web chat user can now send while the agent replies. Before this change, a send during a turn got `409 turn_in_progress` and the client kept the composer locked. Chat apps let a user steer a running reply, queue a follow-up, or cut the reply short. The sidecar now supports all three, and clients opt in per send.

A send without the new `mode` field still gets the 409, so existing clients see no change.

# Design

`POST /api/conversations/{id}/messages` takes an optional `mode`. When the send finds a turn in flight, the sidecar stores it with the queue store and answers `202 {queued, queue_item_id, delivery}`. When no turn is in flight, the send runs at once, as before.

| Mode | Lane | What happens |
|---|---|---|
| `steer` | steer | With no attachments and an agent that sets `supports_steering`, the sidecar forwards the message to the running turn (`delivery: in_turn`). Otherwise it runs right after the turn (`next_turn`). |
| `queue` | queue | Runs as its own turn after every message ahead of it (`next_turn`). |
| `interrupt` | steer | Stops the running turn, keeps its partial reply, and runs the message at once (`now`). |

When a turn ends normally, the sidecar starts the next waiting message as a new turn on the same SSE stream and withholds the `finish` event, so the client sees one continuous stream. The client does not send it again: the sidecar emits the user row as an `injected` event.

An agent's `SteerOutcome` settles a forwarded steer. When the agent delivers it, the sidecar saves the partial reply, adds the user row, and continues the reply in a new bubble, so the thread reads in the order the model saw it. When the agent refuses it, the message waits for the turn to end.

A dispatch takes the same cross-sidecar turn claim as a send. When it fails before the user row is saved, the message goes back in its place. An access check that errors at dispatch keeps the message, and only a denial drops it. A stop, an agent error, a failed forward, or a failed dispatch pauses the queue, because the next message was likely written for a reply that did not finish. The pause holds across reloads (`queue_paused` on the conversation read). The next user send resumes it, and so does running a waiting message by hand.

| Route | Purpose |
|---|---|
| `DELETE /api/conversations/{id}/queue/{itemId}` | Remove a waiting message. 409 `already_forwarded` while the agent holds it. |
| `PUT /api/conversations/{id}/queue/{itemId}` | Replace a waiting message's content, attachments, or model. |
| `POST /api/conversations/{id}/queue/{itemId}/interrupt` | Run that message now, stopping the running turn if there is one. |

Every change to the waiting messages broadcasts a `queue` SSE event with the full list and the pause flag. The conversation read carries the same list as `queued_messages`. `GET /api/agent/config` reports `capabilities.queue` (the sidecar has a chat store) and `capabilities.steer_in_turn` (the agent also sets `supports_steering`).

A per-conversation queue lock orders a dispatch's claim-then-pop against an enqueue's insert-then-recheck. So a message sent as a turn ends is never stranded with no turn to start it (`TestAMessageQueuedAsTheTurnEndsIsNeverStranded`). The lock is released before the forward, because a synchronous transport (`AGENT_TRANSPORT=agentcore`) delivers the reply's END, which dispatches again, before the forward returns (`TestASynchronousTransportCanRunAQueuedMessageWithoutDeadlock`). The end of a turn withholds `finish` only when another dispatch already started the next turn. A claim that starts no turn, such as a branch switch, never holds it back (`TestABareClaimAtTheEndOfATurnDoesNotHoldBackItsFinish`).

An agent reports a delivered steer before the turn's END, so at END any steer still held was never delivered: it returns to waiting and runs next (`TestASteerStillHeldAtTheEndOfATurnRunsNext`). A steer is forwarded only while a turn is running, and an undelivered outcome that frees a held steer starts a dispatch, so a steer that raced the end of its turn still runs (`TestARefusedSteerWhoseTurnAlreadyEndedStillRuns`). A send that claims the turn and then fails before starting one checks the queue again, since its claim may have turned away a queued send's recheck (`TestAFailedSendStillLetsAWaitingMessageRun`). An interrupt answers `delivery: now` only when its message started. An interrupt returns steers the halted turn held to waiting. A late `SteerOutcome` for a steer that is no longer held is ignored, so it cannot land in the turn that replaced its own.

Room chats do not queue, because their send carries a grant the sidecar keeps only in memory. Edits do not queue either. With several sidecars sharing Postgres, a send with a mode on a sidecar that does not own the turn waits in the shared queue, and the owner runs it when its turn ends. An interrupt or in-turn steer there leaves the message waiting in place (`TestAQueuedSendOnTheOtherSidecarRunsAfterTheOwnersTurn`).

# Migration

None. Clients opt in by checking `capabilities.queue` and sending `mode`.
