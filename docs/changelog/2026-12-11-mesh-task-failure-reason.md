# Summary

A mesh task that fails now carries the agent's own reason back to the requester. The adapter used to send `ErrorResponse.message`, which adapter-core always sets to the chat text "The agent couldn't finish its reply. Try again…". A room then showed that text on every failed task, so a person couldn't tell a bad payload from a missing GitHub App install.

# Design

`failureReason` picks the text for a failed task. A task's requester is a program, such as a room's overseer or another agent, so it gets `ErrorResponse.details`, with a leading error name such as `TaskError: ` removed. A plain mesh message, which has no task, keeps `message`, the same as every chat adapter.

When `details` is empty, the task falls back to `message`.

# Migration

None. Requesters receive a more specific failure text on the same status envelope.
