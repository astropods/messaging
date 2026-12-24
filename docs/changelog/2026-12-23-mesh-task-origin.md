# Summary

A room task that a governance policy creates carries `origin`, the exact values the policy's firing saw. The overseer sends it in the task's `data` part, beside `room_task_id` and `inputs`. Node's `meshTask` and Python's `mesh_task` now return it, but only on a task the account's overseer sent.

```ts
const task = meshTask(message);
if (task?.origin?.kind === 'policy') {
  const { policy, subject, trigger, window, evaluation_set } = task.origin;
}
```

```python
task = mesh_task(message)
if task and task.origin and task.origin["kind"] == "policy":
    policy, subject = task.origin["policy"], task.origin["subject"]
```

`onBehalfOf.kind` can now be `policy`, and its `id` is then the policy's id.

# Design

Both SDKs run the same check. They return `origin` only when `platformData.mesh_from` is `<account id>/overseer`. Any other sender gets no `origin`, even if its data part has one: Node leaves it undefined, and Python leaves it `None`.

- The broker sets `mesh_from` from the credential the sender signed in with, and only the overseer's is named `overseer`.
- The account comes from `mesh_to`, which the overseer always addresses as `<account id>/<deployment id>`. The broker refuses sends across accounts, so that account is the agent's own. Any other `mesh_to` fails closed.

This doesn't block tasks that agents create. The overseer delivers every room task to its agent, whoever created it: a member, an observer, a judge, a policy, or an agent through the room API. The check drops `origin` only from a task one agent sends straight to another over the mesh, skipping the room. Today only a policy writes `origin`, so a task an agent creates arrives without one.

`origin` keeps the overseer's snake_case keys. `trigger` keeps the policy's own shape. `policy.run_id` is a string, because the run id can pass 2^53. In Node, `TaskOrigin` is a union with one member today, `PolicyOrigin`. In Python, `origin` is a plain dict, like `on_behalf_of`. Code should read `kind` before the other keys, since another creator may add its own kind later.

# Limitations

- Only `origin` is checked against the sender. The room task id, inputs, and on-behalf-of come from whoever sent the task, as before. Check `mesh_from` before trusting them.
- An agent that parses `mesh_data` itself gets no check.

# Migration

None. `origin` is new, and every other field reads as before.
