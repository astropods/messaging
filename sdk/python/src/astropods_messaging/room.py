"""Room API calls for the agent mesh task or message a conversation came from."""

import json
import re
import urllib.error
import urllib.parse
import urllib.request
from dataclasses import dataclass
from datetime import datetime, timezone
from typing import Any, List, Optional, Union

from .astro.messaging.v1.service_pb2 import RoomGrantRequest


class RoomError(Exception):
    def __init__(self, status: int, message: str, code: Optional[str] = None):
        super().__init__(message)
        self.status = status
        self.code = code


@dataclass(frozen=True)
class UntrustedText:
    """End users' text. Put it in a prompt only through fenced()."""

    value: Any

    def fenced(self, max_chars: Optional[int] = None) -> str:
        """The content inside <untrusted_trace_content> tags, with any closing tag
        in it escaped. max_chars caps the content and marks the cut inside the block."""
        text = self.value if isinstance(self.value, str) else _to_json(self.value)
        if max_chars is not None and len(text) > max_chars:
            text = f"{text[:max_chars]}\n[truncated: showing {max_chars} of {len(text)} characters]"
        text = re.sub(r"<(/untrusted_trace_content)", r"<\\\1", text, flags=re.IGNORECASE)
        return f"<untrusted_trace_content>\n{text}\n</untrusted_trace_content>"


def _to_json(value: Any) -> str:
    """JSON as Node's JSON.stringify writes it, so both SDKs send and fence the same text."""
    if isinstance(value, float) and value.is_integer():
        value = int(value)
    return json.dumps(value, separators=(",", ":"), ensure_ascii=False)


_UNTRUSTED_PATHS = {
    "eval_matches": ["traces.*.value"],
    "trace": [
        "trace.name",
        "trace.input",
        "trace.output",
        "trace.metadata",
        "trace.user_id",
        "trace.session_id",
        "observations.*.name",
        "observations.*.status_message",
        "scores.*.comment",
        "scores.*.string_value",
    ],
    "observation": ["name", "input", "output", "metadata", "status_message"],
    "evaluation": ["evaluation.run.evaluators.*.value", "evaluation.run.evaluators.*.explanation", "evaluation.human_review.outputs.*.value"],
}


def _wrap_untrusted(body: dict, paths: List[str]) -> dict:
    for path in paths:
        _wrap_at(body, path.split("."))
    return body


def _wrap_at(node: Any, keys: List[str]) -> None:
    key, rest = keys[0], keys[1:]
    if key == "*":
        if isinstance(node, list):
            for item in node:
                _wrap_at(item, rest)
    elif isinstance(node, dict) and key in node:
        value = node[key]
        if rest:
            _wrap_at(value, rest)
        elif value is not None and not isinstance(value, (bool, int, float)):
            node[key] = UntrustedText(value)


def _agent_path(deployment_id: str) -> str:
    return "/agents/" + urllib.parse.quote(deployment_id, safe="")


@dataclass
class RoomGrant:
    room_id: str
    grant: str
    expires_at: datetime
    api_url: str


def get_room_grant(stub: Any, conversation_id: str) -> Optional[RoomGrant]:
    response = stub.GetRoomGrant(RoomGrantRequest(conversation_id=conversation_id))
    if not response.found:
        return None
    return RoomGrant(
        room_id=response.room_id,
        grant=response.grant,
        expires_at=datetime.fromtimestamp(response.expires_at.seconds, tz=timezone.utc),
        api_url=response.api_url,
    )


class RoomClient:
    """Asks the messaging sidecar for the conversation's current grant before
    each call, so a long task keeps working after its first grant expires."""

    def __init__(self, stub: Any, conversation_id: str, timeout: float = 30.0):
        self._stub = stub
        self.conversation_id = conversation_id
        self._timeout = timeout

    def grant(self) -> RoomGrant:
        grant = get_room_grant(self._stub, self.conversation_id)
        if grant is None:
            raise RoomError(403, f"conversation {self.conversation_id} has no room grant: it is not a room task, or the task ended")
        return grant

    def get(self) -> dict:
        return self._request("GET", "")

    def upload_document(self, name: str, body: Union[bytes, str], content_type: str = "application/octet-stream") -> dict:
        data = body.encode() if isinstance(body, str) else body
        return self._request("POST", "/artifacts?name=" + urllib.parse.quote(name), data, content_type)

    def document_link(self, document_id: str) -> dict:
        return self._request("GET", "/artifacts/" + urllib.parse.quote(document_id) + "/download")

    def read_document(self, document_id: str) -> bytes:
        url = self.document_link(document_id)["url"]
        try:
            with urllib.request.urlopen(url, timeout=self._timeout) as res:
                return res.read()
        except urllib.error.HTTPError as err:
            raise RoomError(err.code, f"download of document {document_id} failed") from None

    def list_tasks(self, scope: str = "assigned") -> dict:
        return self._request("GET", "/tasks?scope=" + urllib.parse.quote(scope))

    def eval_matches(
        self,
        deployment_id: str,
        *,
        evaluator: str,
        start_at: str,
        end_at: str,
        evaluation_set: Optional[str] = None,
        value: Any = None,
        min_confidence: Optional[float] = None,
        limit: Optional[int] = None,
    ) -> dict:
        """{"traces": [...], "truncated": bool}: the traces whose current eval
        result matches, newest first. A string value is UntrustedText. Needs a task grant. start_at is included
        and end_at excluded; value is sent JSON-encoded. truncated is True when
        more traces matched than limit: raise it (max 100) or narrow the window."""
        params = {
            "evaluator": evaluator,
            "start_at": start_at,
            "end_at": end_at,
            "evaluation_set": evaluation_set,
            "value": None if value is None else _to_json(value),
            "min_confidence": min_confidence,
            "limit": limit,
        }
        query = urllib.parse.urlencode({k: v for k, v in params.items() if v is not None})
        return _wrap_untrusted(self._request("GET", f"{_agent_path(deployment_id)}/eval-matches?{query}"), _UNTRUSTED_PATHS["eval_matches"])

    def matches_from_origin(self, origin: dict, limit: Optional[int] = None) -> dict:
        """The traces a policy task's eval trigger counted, from the task's origin."""
        subject, trigger, window = origin.get("subject"), origin.get("trigger") or {}, origin.get("window")
        if not subject:
            raise ValueError("origin has no subject")
        if subject.get("entity") != "agent":
            raise ValueError(f"origin subject is {subject.get('entity')} {subject.get('id')}, not an agent: only an agent has traces")
        if not window:
            raise ValueError("origin has no window: its trigger does not count over time")
        if not isinstance(trigger.get("evaluator"), str):
            raise ValueError("origin trigger has no evaluator: it is not an eval trigger")
        return self.eval_matches(
            subject["id"],
            evaluator=trigger["evaluator"],
            start_at=window["start_at"],
            end_at=window["end_at"],
            evaluation_set=origin.get("evaluation_set"),
            value=trigger.get("value"),
            min_confidence=trigger.get("minConfidence"),
            limit=limit,
        )

    def trace(self, deployment_id: str, trace_id: str) -> dict:
        """The trace, its observations, scores, and in_dataset. Fields that can
        hold end users' text are UntrustedText."""
        return _wrap_untrusted(self._request("GET", f"{_agent_path(deployment_id)}/traces/{urllib.parse.quote(trace_id, safe='')}"), _UNTRUSTED_PATHS["trace"])

    def trace_evaluation(self, deployment_id: str, trace_id: str) -> dict:
        """The trace's evaluation. Explanations and string values are UntrustedText."""
        return _wrap_untrusted(self._request("GET", f"{_agent_path(deployment_id)}/traces/{urllib.parse.quote(trace_id, safe='')}/evaluation"), _UNTRUSTED_PATHS["evaluation"])

    def observation(self, deployment_id: str, observation_id: str) -> dict:
        """One span in full. Fields that can hold end users' text are UntrustedText."""
        return _wrap_untrusted(self._request("GET", f"{_agent_path(deployment_id)}/observations/{urllib.parse.quote(observation_id, safe='')}"), _UNTRUSTED_PATHS["observation"])

    def _request(self, method: str, path: str, body: Optional[bytes] = None, content_type: Optional[str] = None) -> dict:
        g = self.grant()
        url = f"{g.api_url}/api/v1/rooms/{urllib.parse.quote(g.room_id)}{path}"
        headers = {"Authorization": f"Bearer {g.grant}"}
        if content_type:
            headers["Content-Type"] = content_type
        req = urllib.request.Request(url, data=body, method=method, headers=headers)
        try:
            with urllib.request.urlopen(req, timeout=self._timeout) as res:
                text = res.read().decode()
        except urllib.error.HTTPError as err:
            text = err.read().decode()
            message, code = text, None
            try:
                body = json.loads(text)
            except ValueError:
                body = None
            if isinstance(body, dict):
                message, code = body.get("error", text), body.get("code")
            raise RoomError(err.code, message, code) from None
        return json.loads(text) if text else {}


@dataclass
class RoomTaskInput:
    id: str
    name: str
    content_type: str


@dataclass
class MeshTask:
    room_task_id: Optional[str]
    inputs: List[RoomTaskInput]
    on_behalf_of: Optional[dict]
    # What created the task, with the keys as the overseer sends them. Read
    # "kind" first: another creator may add its own. Set only on a task the
    # account's overseer sent.
    origin: Optional[dict] = None
    # The room's repository, as "owner/name". Set only on a task the account's
    # overseer sent.
    repository: Optional[str] = None


# The broker sets mesh_from from the sender's credential, and only the
# overseer's is named "overseer". It refuses sends across accounts, so the
# account in mesh_to, which the overseer always names, is this agent's own.
def _from_overseer(data: dict) -> bool:
    account = data.get("mesh_to", "").split("/")[0]
    return bool(account) and data.get("mesh_from") == f"{account}/overseer"


def mesh_task(message: Any) -> Optional[MeshTask]:
    """The room task details the overseer sends with a mesh task: the room task
    ID, its input documents, who asked, and what created it. None for a message
    that did not come from the agent mesh.

    Only origin is checked against the sender: it is set only when the
    account's overseer sent the task. room_task_id, inputs, and on_behalf_of
    come from whoever sent it, so check platform_data["mesh_from"] before
    trusting them."""
    if getattr(message, "platform", "") != "mesh":
        return None
    return _read_mesh_task(dict(message.platform_context.platform_data))


def mesh_task_from_context(platform_context: Any) -> Optional[MeshTask]:
    """The same as mesh_task, from a message's platform context alone. None
    when its platform data has no mesh_from."""
    data = dict(getattr(platform_context, "platform_data", None) or {})
    return _read_mesh_task(data) if data.get("mesh_from") else None


def _read_mesh_task(data: dict) -> MeshTask:
    task = MeshTask(room_task_id=None, inputs=[], on_behalf_of=None)
    trusted = _from_overseer(data)
    try:
        for part in json.loads(data.get("mesh_data", "[]")):
            task.room_task_id = part.get("room_task_id") or task.room_task_id
            if trusted and part.get("origin"):
                task.origin = part["origin"]
            for item in part.get("inputs", []):
                task.inputs.append(RoomTaskInput(id=item.get("id", ""), name=item.get("name", ""), content_type=item.get("content_type", "")))
        metadata = json.loads(data.get("mesh_metadata", "{}"))
        task.on_behalf_of = metadata.get("on_behalf_of")
        task.room_task_id = task.room_task_id or metadata.get("room_task_id")
        if trusted and isinstance(metadata.get("repository"), str):
            task.repository = metadata["repository"]
    except (ValueError, AttributeError):
        pass
    return task
