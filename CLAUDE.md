# messaging

## Client SDKs change together

The TypeScript SDK (`sdk/node`, npm) and the Python SDK (`sdk/python`, PyPI) ship the same helpers for agents:

| Helper | Node | Python |
| --- | --- | --- |
| Room API client | `RoomClient` | `RoomClient` |
| Room task details | `meshTask` | `mesh_task` |
| Room grant | `MessagingClient.getRoomGrant` | `get_room_grant` |
| Saved conversation id | `deriveSavedConversationId` | `derive_saved_conversation_id` |

A change to what one of them returns or accepts gets the same change, with a test, in the other, in the same pull request. If one is left out on purpose, the pull request says why.

This holds when a task, issue, or spec names only one of them, such as `meshTask`. That usually means the helper, not one language. Ask before you change one SDK alone.

`pkg/client` is the Go client for the gRPC service. It has none of these helpers.
