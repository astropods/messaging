import json
from types import SimpleNamespace

from astropods_messaging import mesh_task


def message(platform, platform_data):
    return SimpleNamespace(platform=platform, platform_context=SimpleNamespace(platform_data=platform_data))


def test_mesh_task_reads_the_room_task_its_inputs_and_who_asked():
    task = mesh_task(message("mesh", {
        "mesh_data": '[{"room_task_id":"rt_1","inputs":[{"id":"a1","name":"q3.pdf","content_type":"application/pdf"}]}]',
        "mesh_metadata": '{"on_behalf_of":{"kind":"user","id":"user-1"},"room_task_id":"rt_1"}',
    }))
    assert task.room_task_id == "rt_1"
    assert [(i.id, i.name, i.content_type) for i in task.inputs] == [("a1", "q3.pdf", "application/pdf")]
    assert task.on_behalf_of == {"kind": "user", "id": "user-1"}


def test_mesh_task_is_none_for_a_message_from_another_platform():
    assert mesh_task(message("slack", {})) is None


ORIGIN = {
    "kind": "policy",
    "policy": {"id": "pol_1", "name": "PII leaks", "version": 3, "run_id": "9007199254740993"},
    "subject": {"entity": "agent", "id": "dep_9", "name": "sasbot"},
    "trigger": {"kind": "agent_eval_count", "evaluator": "exposed_pii", "comparison": "above", "threshold": 0, "hours": 24},
    "window": {"start_at": "2026-12-16T10:00:00.412Z", "end_at": "2026-12-17T10:00:00.412Z"},
    "evaluation_set": "preset/default-evaluation",
}


def policy_task(sender):
    return message("mesh", {
        "mesh_from": sender,
        "mesh_to": "acct_1/dep_1",
        "mesh_data": json.dumps([{"room_task_id": "rt_1", "inputs": [], "chain": [], "origin": ORIGIN}]),
        "mesh_metadata": '{"on_behalf_of":{"kind":"policy","id":"pol_1"},"room_task_id":"rt_1"}',
    })


def test_mesh_task_reads_the_origin_of_a_task_the_accounts_overseer_sent():
    task = mesh_task(policy_task("acct_1/overseer"))
    assert task.room_task_id == "rt_1"
    assert task.on_behalf_of == {"kind": "policy", "id": "pol_1"}
    assert task.origin == ORIGIN


def test_mesh_task_leaves_out_the_origin_of_the_same_task_from_another_agent():
    assert mesh_task(policy_task("acct_1/dep_2")).origin is None


def test_mesh_task_leaves_out_the_origin_of_the_same_task_from_another_accounts_overseer():
    assert mesh_task(policy_task("acct_2/overseer")).origin is None
