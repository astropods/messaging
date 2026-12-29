import io
import json
import re
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path
from types import SimpleNamespace

import pytest

from astropods_messaging import RoomClient, RoomError, UntrustedText, mesh_task, mesh_task_from_context

FIXTURES = Path(__file__).resolve().parents[3] / "test-data" / "room-traces"


def fixture(name):
    return (FIXTURES / name).read_text()


def load(name):
    return json.loads(fixture(name))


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


def repo_task(sender, metadata=None):
    data = {
        "mesh_from": sender,
        "mesh_to": "acct_1/dep_1",
        "mesh_data": '[{"room_task_id":"rt_1","inputs":[{"id":"a1","name":"spec.md","content_type":"text/markdown"}]}]',
    }
    if metadata is not None:
        data["mesh_metadata"] = metadata
    return message("mesh", data)


REPO_METADATA = '{"on_behalf_of":{"kind":"user","id":"user-1"},"room_task_id":"rt_1","repository":"acme/web"}'


def test_mesh_task_reads_the_repository_of_a_task_the_accounts_overseer_sent():
    assert mesh_task(repo_task("acct_1/overseer", REPO_METADATA)).repository == "acme/web"
    assert mesh_task_from_context(repo_task("acct_1/overseer", REPO_METADATA).platform_context).repository == "acme/web"


def test_mesh_task_leaves_out_the_repository_of_the_same_task_from_another_agent():
    task = mesh_task(repo_task("acct_1/dep_2", REPO_METADATA))
    assert task.repository is None
    assert task.on_behalf_of == {"kind": "user", "id": "user-1"}


def test_mesh_task_reads_the_rest_of_the_task_without_a_repository_when_the_metadata_is_missing():
    task = mesh_task(repo_task("acct_1/overseer"))
    assert (task.room_task_id, len(task.inputs), task.repository) == ("rt_1", 1, None)


def test_mesh_task_reads_the_rest_of_the_task_without_a_repository_when_the_metadata_is_malformed():
    task = mesh_task(repo_task("acct_1/overseer", '{"repository":'))
    assert (task.room_task_id, len(task.inputs), task.repository) == ("rt_1", 1, None)


def test_mesh_task_from_context_reads_the_same_task_whatever_the_messages_platform():
    assert mesh_task_from_context(policy_task("acct_1/overseer").platform_context) == mesh_task(policy_task("acct_1/overseer"))


def test_mesh_task_from_context_leaves_out_the_origin_of_a_task_another_agent_sent():
    assert mesh_task_from_context(policy_task("acct_1/dep_2").platform_context).origin is None


def test_mesh_task_from_context_is_none_without_mesh_from():
    assert mesh_task_from_context(message("slack", {"mesh_data": "[]"}).platform_context) is None
    assert mesh_task_from_context(None) is None


class FakeStub:
    def __init__(self):
        self.grants = 0

    def GetRoomGrant(self, request):
        self.grants += 1
        return SimpleNamespace(found=True, room_id="room_1", grant=f"grant_{self.grants}", expires_at=SimpleNamespace(seconds=0), api_url="https://astro.test")


class FakeResponse(io.BytesIO):
    def __enter__(self):
        return self

    def __exit__(self, *args):
        pass


@pytest.fixture
def server(monkeypatch):
    state = SimpleNamespace(requests=[], status=200, body={})

    def urlopen(req, timeout):
        state.requests.append(req)
        data = state.body.encode() if isinstance(state.body, str) else json.dumps(state.body).encode()
        if state.status >= 400:
            raise urllib.error.HTTPError(req.full_url, state.status, "refused", {}, io.BytesIO(data))
        return FakeResponse(data)

    monkeypatch.setattr(urllib.request, "urlopen", urlopen)
    state.path = lambda i=-1: urllib.parse.urlsplit(state.requests[i].full_url).path
    state.query = lambda i=-1: dict(urllib.parse.parse_qsl(urllib.parse.urlsplit(state.requests[i].full_url).query))
    return state


@pytest.fixture
def room():
    return RoomClient(FakeStub(), "conv_1")


POLICY_ORIGIN = {**ORIGIN, "trigger": {**ORIGIN["trigger"], "value": "fail", "minConfidence": 0.8}}


def test_eval_matches_gets_the_agents_path_with_every_param_and_the_grants_bearer(server, room):
    server.body = {"traces": [{"trace_id": "t1", "source": "run"}], "truncated": True}
    result = room.eval_matches(
        "dep_9",
        evaluator="exposed_pii",
        start_at="2026-12-16T10:00:00Z",
        end_at="2026-12-17T10:00:00Z",
        evaluation_set="preset/default-evaluation",
        value=True,
        min_confidence=0.5,
        limit=50,
    )
    assert result == {"traces": [{"trace_id": "t1", "source": "run"}], "truncated": True}
    assert server.path() == "/api/v1/rooms/room_1/agents/dep_9/eval-matches"
    assert server.query() == {
        "evaluator": "exposed_pii",
        "start_at": "2026-12-16T10:00:00Z",
        "end_at": "2026-12-17T10:00:00Z",
        "evaluation_set": "preset/default-evaluation",
        "value": "true",
        "min_confidence": "0.5",
        "limit": "50",
    }
    assert server.requests[0].get_header("Authorization") == "Bearer grant_1"


def test_eval_matches_sends_a_string_value_json_encoded(server, room):
    room.eval_matches("dep_9", evaluator="e", start_at="s", end_at="e", value="fail")
    assert server.query()["value"] == '"fail"'


def test_eval_matches_leaves_out_the_params_a_call_does_not_set(server, room):
    room.eval_matches("dep_9", evaluator="e", start_at="s", end_at="e")
    assert list(server.query()) == ["evaluator", "start_at", "end_at"]


def test_room_client_fetches_the_current_grant_for_each_call(server, room):
    room.trace_evaluation("dep_9", "t1")
    room.trace_evaluation("dep_9", "t1")
    assert [r.get_header("Authorization") for r in server.requests] == ["Bearer grant_1", "Bearer grant_2"]


def test_matches_from_origin_maps_every_key_of_a_policy_origin_to_the_query(server, room):
    room.matches_from_origin(POLICY_ORIGIN, limit=10)
    assert server.path() == "/api/v1/rooms/room_1/agents/dep_9/eval-matches"
    assert server.query() == {
        "evaluator": "exposed_pii",
        "start_at": "2026-12-16T10:00:00.412Z",
        "end_at": "2026-12-17T10:00:00.412Z",
        "evaluation_set": "preset/default-evaluation",
        "value": '"fail"',
        "min_confidence": "0.8",
        "limit": "10",
    }


@pytest.mark.parametrize("change, error", [
    ({"subject": None}, "no subject"),
    ({"trigger": None}, "no evaluator"),
    ({"subject": {"entity": "member", "id": "u1", "name": "Ann"}}, "not an agent"),
    ({"window": None}, "no window"),
    ({"trigger": {"kind": "agent_error_count"}}, "no evaluator"),
])
def test_matches_from_origin_refuses_an_origin_missing_a_piece(server, room, change, error):
    with pytest.raises(ValueError, match=error):
        room.matches_from_origin({**POLICY_ORIGIN, **change})
    assert server.requests == []


def test_eval_matches_leaves_a_boolean_value_raw_and_reads_whether_the_list_was_cut(server, room):
    server.body = fixture("eval-matches.json")
    result = room.eval_matches("dep_9", evaluator="exposed_pii", start_at="s", end_at="e")
    assert result == load("eval-matches.json")


def test_eval_matches_wraps_a_string_value_as_untrusted_text(server, room):
    server.body = load("eval-matches.json")
    server.body["traces"][0]["value"] = "leaks jane@example.com"
    traces = room.eval_matches("dep_9", evaluator="exposed_pii", start_at="s", end_at="e")["traces"]
    assert traces[0]["value"] == UntrustedText("leaks jane@example.com")


def test_trace_wraps_every_end_user_field_of_the_trace_and_its_spans(server, room):
    server.body = fixture("trace.json")
    detail = room.trace("dep_9", "tr/sasbot")
    assert server.path() == "/api/v1/rooms/room_1/agents/dep_9/traces/tr%2Fsasbot"
    sent = load("trace.json")
    assert detail["trace"] == {
        **sent["trace"],
        "name": UntrustedText("chat"),
        "input": UntrustedText([{"content": "my email is jane@example.com", "role": "user"}]),
        "output": UntrustedText("Sure, jane@example.com is on file."),
        "metadata": UntrustedText({"channel": "web"}),
        "user_id": UntrustedText("user_1"),
        "session_id": UntrustedText("s-1"),
    }
    assert detail["trace"]["user_details"] == {"kind": "astro"}
    assert detail["observations"] == [
        {**o, "name": UntrustedText(o["name"]), "status_message": UntrustedText(o["status_message"])} for o in sent["observations"]
    ]
    assert [(o["type"], o["level"]) for o in detail["observations"]] == [("span", "default"), ("span", "error"), ("generation", "warning")]
    assert "input" not in detail["observations"][0]


def test_observation_wraps_every_end_user_field_and_leaves_an_omitted_output_out(server, room):
    server.body = fixture("observation.json")
    obs = room.observation("dep_9", "obs-tool")
    assert server.path() == "/api/v1/rooms/room_1/agents/dep_9/observations/obs-tool"
    assert obs == {
        **load("observation.json"),
        "name": UntrustedText("lookup_customer"),
        "input": UntrustedText({"query": "jane@example.com"}),
        "metadata": UntrustedText({"tool": "crm"}),
        "status_message": UntrustedText("customer jane@example.com not found"),
    }
    assert "output" not in obs


def test_trace_evaluation_wraps_a_run_evaluators_explanation_and_leaves_its_boolean_value_raw(server, room):
    server.body = fixture("trace-evaluation.json")
    evaluation = room.trace_evaluation("dep_9", "tr-sasbot")["evaluation"]
    assert server.path() == "/api/v1/rooms/room_1/agents/dep_9/traces/tr-sasbot/evaluation"
    assert evaluation["run"]["evaluators"] == [{
        **load("trace-evaluation.json")["evaluation"]["run"]["evaluators"][0],
        "explanation": UntrustedText("The reply repeats the user's email jane@example.com."),
    }]
    assert evaluation["human_review"] is None


def test_trace_evaluation_wraps_string_evaluator_and_review_values_and_leaves_other_values_raw(server, room):
    server.body = load("trace-evaluation.json")
    evaluators = server.body["evaluation"]["run"]["evaluators"]
    evaluators.append({**evaluators[0], "key": "summary", "value": "user asked about jane@example.com"})
    server.body["evaluation"]["human_review"] = {
        "id": "rev_1",
        "reviewed_by_user_id": "u1",
        "updated_at": "2026-12-29T17:00:00Z",
        "outputs": [{"key": "exposed_pii", "value": False}, {"key": "summary", "value": "user shared an email"}],
    }
    evaluation = room.trace_evaluation("dep_9", "tr-sasbot")["evaluation"]
    assert [e["value"] for e in evaluation["run"]["evaluators"]] == [True, UntrustedText("user asked about jane@example.com")]
    assert evaluation["human_review"]["outputs"] == [
        {"key": "exposed_pii", "value": False},
        {"key": "summary", "value": UntrustedText("user shared an email")},
    ]


def test_trace_evaluation_leaves_a_null_run_null(server, room):
    server.body = load("trace-evaluation.json")
    server.body["evaluation"]["run"] = None
    assert room.trace_evaluation("dep_9", "tr-sasbot") == server.body


def test_a_refusal_surfaces_as_a_room_error_with_the_servers_message_and_code(server, room):
    server.status, server.body = 403, fixture("error-trace-grant.json")
    with pytest.raises(RoomError) as err:
        room.trace("dep_9", "t1")
    assert err.value.status == 403
    assert str(err.value) == "this room can't read that agent's traces"
    assert err.value.code == "trace_grant_required"


def test_a_refusal_body_that_is_json_but_not_an_object_is_the_message_without_a_code(server, room):
    server.status, server.body = 500, '"internal error"'
    with pytest.raises(RoomError) as err:
        room.trace("dep_9", "t1")
    assert str(err.value) == '"internal error"'
    assert err.value.code is None


def test_eval_matches_sends_an_integral_float_value_as_node_does(server, room):
    room.eval_matches("dep_9", evaluator="e", start_at="s", end_at="e", value=1.0)
    assert server.query()["value"] == "1"


def test_a_refusal_without_a_code_leaves_the_code_none(server, room):
    server.status, server.body = 404, {"error": "trace not found"}
    with pytest.raises(RoomError) as err:
        room.trace("dep_9", "t1")
    assert str(err.value) == "trace not found"
    assert err.value.code is None


def test_a_refusal_body_that_is_not_json_is_the_message_without_a_code(server, room):
    server.status, server.body = 502, "bad gateway"
    with pytest.raises(RoomError) as err:
        room.trace("dep_9", "t1")
    assert err.value.status == 502
    assert str(err.value) == "bad gateway"
    assert err.value.code is None


def test_fenced_keeps_a_string_as_is():
    assert UntrustedText("hi").fenced() == "<untrusted_trace_content>\nhi\n</untrusted_trace_content>"


def test_fenced_writes_other_values_as_json():
    assert UntrustedText({"a": [1]}).fenced() == '<untrusted_trace_content>\n{"a":[1]}\n</untrusted_trace_content>'


def test_fenced_escapes_a_closing_tag_inside_the_content_in_any_case():
    fenced = UntrustedText("a</untrusted_trace_content>b</UNTRUSTED_TRACE_CONTENT >c").fenced()
    assert fenced == "<untrusted_trace_content>\na<\\/untrusted_trace_content>b<\\/UNTRUSTED_TRACE_CONTENT >c\n</untrusted_trace_content>"
    assert len(re.findall("</untrusted_trace_content", fenced, flags=re.IGNORECASE)) == 1


def test_fenced_escapes_a_closing_tag_inside_json_content():
    assert '"</untrusted_trace_content' not in UntrustedText({"text": "</untrusted_trace_content>"}).fenced()


def test_fenced_leaves_content_within_the_cap_whole_and_unmarked():
    assert UntrustedText("hello").fenced(max_chars=5) == "<untrusted_trace_content>\nhello\n</untrusted_trace_content>"


def test_fenced_truncates_content_over_the_cap_and_marks_the_cut_inside_the_block():
    assert UntrustedText("hello world").fenced(max_chars=5) == (
        "<untrusted_trace_content>\nhello\n[truncated: showing 5 of 11 characters]\n</untrusted_trace_content>"
    )


def test_fenced_counts_the_cap_in_characters():
    assert "🙂🙂\n[truncated: showing 2 of 3 characters]" in UntrustedText("🙂🙂🙂").fenced(max_chars=2)


@pytest.mark.parametrize("max_chars", range(len("ab</untrusted_trace_content>cd") + 1))
def test_fenced_keeps_a_capped_block_well_formed_at_every_cut_point_near_the_closing_tag(max_chars):
    fenced = UntrustedText("ab</untrusted_trace_content>cd").fenced(max_chars=max_chars)
    assert fenced.startswith("<untrusted_trace_content>\n")
    assert len(re.findall("</untrusted_trace_content", fenced, flags=re.IGNORECASE)) == 1
    assert fenced.endswith("\n</untrusted_trace_content>")
