import json
from pathlib import Path
from types import ModuleType
from typing import Any

import factory
import httpx
import pytest
import runtime
from server import load_tools

TOOLS_FILE = Path(__file__).parent.parent / "tools" / "factory.py"

# What a fake blobstore keeps of each PUT: the content, the creator and the trace ID, by object ID.
type Stored = dict[str, tuple[str, str, str]]


@pytest.fixture
def tools() -> ModuleType:
    module = load_tools(TOOLS_FILE)
    assert module is not None
    return module


def fake_blobstore(objects: dict[str, str], stored: Stored | None = None, requests: list[httpx.Request] | None = None) -> factory.Blobstore:
    def handle(request: httpx.Request) -> httpx.Response:
        if requests is not None:
            requests.append(request)
        path = request.url.path
        if request.method == "PUT" and path.startswith("/blobs/"):
            assert stored is not None
            stored[path.removeprefix("/blobs/")] = (
                request.content.decode(),
                request.headers["X-Creator"],
                request.headers["X-Trace-Id"],
            )
            return httpx.Response(204)
        if path.startswith("/blobs/") and path.removeprefix("/blobs/") in objects:
            return httpx.Response(200, text=objects[path.removeprefix("/blobs/")])
        if path == "/list/runs":
            return httpx.Response(200, json={"prefix": "runs", "directories": ["42"], "objects": []})
        return httpx.Response(404, text="object not found")

    return factory.Blobstore("http://blobstore", transport=httpx.MockTransport(handle))


def test_assess_short_text(tools: ModuleType) -> None:
    result = tools._assess("Add a button. It must be blue.")
    assert result == {
        "words": 7,
        "sentences": 2,
        "requirements": 1,
        "components": 0,
        "score": 1,
        "reasons": ["short text with few requirements and components"],
    }


def test_assess_complex_text(tools: ModuleType) -> None:
    names = "Alpha Bravo Charlie Delta Echo Foxtrot Golf Hotel India Juliet"
    lines = [f"The service must call {name} and should log it." for name in names.split()]
    text = "\n".join(lines) + "\n" + "word " * 300
    result = tools._assess(text)
    assert result["requirements"] == 10
    assert result["components"] == 10
    assert result["words"] > 300
    assert result["score"] == 4
    assert len(result["reasons"]) == 3


def test_assess_ignores_sentence_initial_capitals(tools: ModuleType) -> None:
    assert tools._assess("The API needs Redis. Then it shall stop.")["components"] == 2


def test_analyze_task_complexity_reads_artifact(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(tools, "blobstore", fake_blobstore({"runs/1/task.md": "We need a Kafka consumer."}))
    result = tools.analyze_task_complexity("runs/1/task.md")
    assert result["object_id"] == "runs/1/task.md"
    assert result["requirements"] == 1
    assert result["components"] == 1


def test_artifact_round_trip(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    stored: Stored = {}
    requests: list[httpx.Request] = []
    monkeypatch.setattr(tools, "blobstore", fake_blobstore({"a/b": "hello"}, stored, requests))
    monkeypatch.setattr(runtime, "current", type("Current", (), {"get": staticmethod(lambda: {"agent": "agent@v1", "trace": "t1"})})())
    assert tools.get_artifact("a/b") == "hello"
    assert tools.put_artifact("a/c", "text") == "a/c"
    assert stored == {"a/c": ("text", "agent@v1", "t1")}
    put_request = next(request for request in requests if request.method == "PUT")
    assert put_request.headers["If-None-Match"] == "*"
    assert tools.list_artifacts("runs/")["directories"] == ["42"]
    with pytest.raises(factory.NotFoundError):
        tools.get_artifact("missing")


@pytest.mark.parametrize("object_id", ["", "../x", "a//b", ".hidden", "a/b c"])
def test_invalid_object_ids_are_rejected(object_id: str) -> None:
    with pytest.raises(ValueError):
        fake_blobstore({}).get(object_id)


def test_get_policy(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    def handle(request: httpx.Request) -> httpx.Response:
        if request.url.path == "/policies/coding/latest":
            body = {"name": "coding", "version": "v2", "created": "", "creator": "", "files": {"policy.md": "# Rules"}}
            return httpx.Response(200, content=json.dumps(body))
        return httpx.Response(404)

    registry = factory.PolicyRegistry("http://registry", transport=httpx.MockTransport(handle))
    monkeypatch.setattr(tools, "policies", registry)
    assert tools.get_policy("coding") == "# Rules"
    assert "does not exist" in tools.get_policy("other", "v1")


SESSION = "user-sessions/t1/step-a"


def fake_session_store(files: dict[str, str], stored: Stored | None = None, session: str = SESSION) -> factory.Blobstore:
    prefix = f"{session}/files"

    def handle(request: httpx.Request) -> httpx.Response:
        path = request.url.path
        if request.method == "PUT" and path.startswith(f"/blobs/{prefix}/"):
            assert stored is not None
            stored[path.removeprefix("/blobs/")] = (
                request.content.decode(),
                request.headers["X-Creator"],
                request.headers["X-Trace-Id"],
            )
            return httpx.Response(204)
        if path.startswith(f"/blobs/{prefix}/") and path.removeprefix(f"/blobs/{prefix}/") in files:
            return httpx.Response(200, text=files[path.removeprefix(f"/blobs/{prefix}/")])
        if path == f"/list/{prefix}" and files:
            objects = [{"id": f"{prefix}/{name}", "size": len(text.encode())} for name, text in files.items()]
            return httpx.Response(200, json={"prefix": prefix, "directories": [], "objects": objects})
        return httpx.Response(404, text="object not found")

    return factory.Blobstore("http://blobstore", transport=httpx.MockTransport(handle))


def test_list_session_files(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(tools, "blobstore", fake_session_store({"notes.md": "héllo", "data.json": "{}"}))
    assert tools.list_session_files(SESSION) == {
        "session": SESSION,
        "files": [{"name": "notes.md", "size": 6}, {"name": "data.json", "size": 2}],
    }


def test_list_session_files_empty_session(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(tools, "blobstore", fake_session_store({}))
    assert tools.list_session_files(SESSION) == {"session": SESSION, "files": []}


def test_read_session_file_numbers_lines(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(tools, "blobstore", fake_session_store({"notes.md": "one\ntwo\nthree\nfour\n"}))
    assert tools.read_session_file(SESSION, "notes.md") == "     1\tone\n     2\ttwo\n     3\tthree\n     4\tfour"
    assert tools.read_session_file(SESSION, "notes.md", 2, 3) == "     2\ttwo\n     3\tthree"
    assert tools.read_session_file(SESSION, "notes.md", 3) == "     3\tthree\n     4\tfour"
    assert tools.read_session_file(SESSION, "notes.md", 0, 1) == "     1\tone"
    assert tools.read_session_file(SESSION, "notes.md", 4, 99) == "     4\tfour"


def test_read_session_file_range_outside_file(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(tools, "blobstore", fake_session_store({"notes.md": "one\ntwo\n", "empty.txt": ""}))
    assert tools.read_session_file(SESSION, "notes.md", 3) == "Line 3 is outside notes.md, which has 2 lines."
    assert "end_line 1 is before start_line 2" in tools.read_session_file(SESSION, "notes.md", 2, 1)
    assert "must be 0 or greater" in tools.read_session_file(SESSION, "notes.md", -1)
    assert tools.read_session_file(SESSION, "empty.txt") == "empty.txt is empty."
    with pytest.raises(factory.NotFoundError):
        tools.read_session_file(SESSION, "missing.md")


def test_search_session_files(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    files = {"notes.md": "Alpha\nbeta 12\n", "data.json": '{"beta": 7}\n'}
    monkeypatch.setattr(tools, "blobstore", fake_session_store(files))
    assert tools.search_session_files(SESSION, r"beta\W+\d") == {
        "matches": [
            {"file": "notes.md", "line": 2, "text": "beta 12"},
            {"file": "data.json", "line": 1, "text": '{"beta": 7}'},
        ],
        "truncated": False,
    }
    assert tools.search_session_files(SESSION, "(?i)ALPHA", "notes.md")["matches"] == [{"file": "notes.md", "line": 1, "text": "Alpha"}]
    assert tools.search_session_files(SESSION, "beta", "data.json")["matches"][0]["file"] == "data.json"
    assert tools.search_session_files(SESSION, "nothing") == {"matches": [], "truncated": False}


def test_search_session_files_caps_matches(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(tools, "blobstore", fake_session_store({"a.txt": "x\n" * 200, "b.txt": "x\n"}))
    exact = tools.search_session_files(SESSION, "x", "a.txt")
    assert len(exact["matches"]) == 200
    assert exact["truncated"] is False
    capped = tools.search_session_files(SESSION, "x")
    assert len(capped["matches"]) == 200
    assert capped["truncated"] is True
    assert capped["matches"][-1] == {"file": "a.txt", "line": 200, "text": "x"}


def test_search_session_files_invalid_regex(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(tools, "blobstore", fake_session_store({"a.txt": "x"}))
    with pytest.raises(ValueError, match="invalid regular expression"):
        tools.search_session_files(SESSION, "(unclosed")


@pytest.mark.parametrize("pattern", ["a{99999999999}", "(" * 5000 + ")" * 5000])
def test_search_session_files_rejects_patterns_that_do_not_compile(
    tools: ModuleType, monkeypatch: pytest.MonkeyPatch, pattern: str
) -> None:
    monkeypatch.setattr(tools, "blobstore", fake_session_store({"a.txt": "x"}))
    with pytest.raises(ValueError, match="invalid regular expression"):
        tools.search_session_files(SESSION, pattern)


def test_write_session_file(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    stored: Stored = {}
    session = "user-sessions/t1/route/step-a"
    monkeypatch.setattr(tools, "blobstore", fake_session_store({}, stored, session))
    assert tools.write_session_file(session, "plan.md", "# Plan") == f"{session}/files/plan.md"
    assert stored == {f"{session}/files/plan.md": ("# Plan", "tool-gateway", "t1")}


@pytest.mark.parametrize(
    "session",
    [
        "",
        "user-sessions",
        "user-sessions/t1",
        "user-sessions/t1/",
        "/user-sessions/t1/step-a",
        "user-sessions/t1/step-a/",
        "user-sessions//step-a",
        "user-sessions/../runs/step-a",
        "user-sessions/t1/..",
        "runs/t1/step-a",
        "user-sessions-x/t1/step-a",
        "user-sessions/t1/step a",
        "user-sessions/t1/step-a\n",
        "user-sessions/t1\n/step-a",
    ],
)
def test_session_tools_reject_invalid_session(tools: ModuleType, monkeypatch: pytest.MonkeyPatch, session: str) -> None:
    stored: Stored = {}
    monkeypatch.setattr(tools, "blobstore", fake_session_store({"a.md": "x"}, stored))
    for call in (
        lambda: tools.list_session_files(session),
        lambda: tools.read_session_file(session, "a.md"),
        lambda: tools.search_session_files(session, "x"),
        lambda: tools.search_session_files(session, "x", "a.md"),
        lambda: tools.write_session_file(session, "a.md", "x"),
    ):
        with pytest.raises(ValueError, match="invalid session"):
            call()
    assert stored == {}


@pytest.mark.parametrize(
    "name",
    ["", "a", "a.yaml", "a.png", ".hidden.md", "-a.md", "../a.md", "sub/a.md", "a b.md", "a.md/", "a.MD", "a" * 101 + ".md", "a.md\n"],
)
def test_session_tools_reject_invalid_file_name(tools: ModuleType, monkeypatch: pytest.MonkeyPatch, name: str) -> None:
    stored: Stored = {}
    monkeypatch.setattr(tools, "blobstore", fake_session_store({"a.md": "x"}, stored))
    with pytest.raises(ValueError, match="invalid file name"):
        tools.read_session_file(SESSION, name)
    with pytest.raises(ValueError, match="invalid file name"):
        tools.write_session_file(SESSION, name, "x")
    if name:
        with pytest.raises(ValueError, match="invalid file name"):
            tools.search_session_files(SESSION, "x", name)
    assert stored == {}


def test_search_session_files_stops_a_runaway_pattern(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(tools, "blobstore", fake_session_store({"a.txt": "a" * 60 + "b\n"}))
    monkeypatch.setattr(tools, "_search_seconds", lambda: 0.5)
    with pytest.raises(ValueError, match="took too long"):
        tools.search_session_files(SESSION, "(a+)+$")
    # A normal search still works afterwards.
    assert tools.search_session_files(SESSION, "b$")["matches"][0]["line"] == 1


TEAM = "teams/t1/build"
TEAM_INFO: dict[str, object] = {
    "lead": "lead",
    "members": [
        {"name": "lead", "kind": "agent", "ref": "demo/lead@v1", "description": "Leads the team."},
        {"name": "coder", "kind": "agent", "ref": "demo/coder@v1", "description": "Writes the code."},
        {"name": "tester", "kind": "agent", "ref": "demo/tester@v1", "description": "Writes the tests."},
    ],
    "channels": [
        {"id": "coder--lead", "members": ["coder", "lead"]},
        {"id": "lead--tester", "members": ["lead", "tester"]},
        {"id": "lead--workflow", "members": ["lead", "workflow"]},
    ],
    "trace_id": "t1",
    "step_id": "build",
}


class TeamStore(factory.Blobstore):
    """A blobstore that also records the creator and the trace ID of each PUT, by object ID."""

    creators: dict[str, tuple[str, str]]


def fake_team_store(objects: dict[str, object], team: str = TEAM) -> tuple[TeamStore, dict[str, str]]:
    """A blobstore holding one team; objects maps paths below the team to text or JSON values."""
    blobs = {
        f"{team}/{path}": value if isinstance(value, str) else json.dumps(value)
        for path, value in {"team.json": TEAM_INFO, **objects}.items()
    }
    creators: dict[str, tuple[str, str]] = {}

    def handle(request: httpx.Request) -> httpx.Response:
        path = request.url.path
        if request.method == "PUT" and path.startswith("/blobs/"):
            blobs[path.removeprefix("/blobs/")] = request.content.decode()
            creators[path.removeprefix("/blobs/")] = (request.headers["X-Creator"], request.headers["X-Trace-Id"])
            return httpx.Response(204)
        if path.startswith("/blobs/") and path.removeprefix("/blobs/") in blobs:
            return httpx.Response(200, text=blobs[path.removeprefix("/blobs/")])
        if path.startswith("/list/"):
            prefix = path.removeprefix("/list/")
            found = [{"id": key, "size": len(text.encode())} for key, text in blobs.items() if key.startswith(prefix + "/")]
            if found:
                return httpx.Response(200, json={"prefix": prefix, "directories": [], "objects": found})
        return httpx.Response(404, text="object not found")

    store = TeamStore("http://blobstore", transport=httpx.MockTransport(handle))
    store.creators = creators
    return store, blobs


def _ch_can_send(ch: dict[str, Any], member: str) -> bool:
    if member not in ch["members"]:
        return False
    if ch.get("senders"):
        return member in ch["senders"]
    return not ch.get("from") or ch["from"] == member


def _ch_direction(ch: dict[str, Any], member: str) -> str:
    sends = _ch_can_send(ch, member)
    others = any(m != member and _ch_can_send(ch, m) for m in ch["members"])
    if sends and others:
        return "both"
    return "send" if sends else "receive"


def _check_team_member(team: str, member: str, members: dict[str, Any]) -> httpx.Response | None:
    if team != TEAM:
        return httpx.Response(404, json={"error": f"team {team!r} does not exist"})
    if member not in members:
        return httpx.Response(422, json={"error": f"{member!r} is not a member of this team. Members: {list(members)}"})
    return None


def _reply_channels(
    team: str,
    member: str,
    members: dict[str, Any],
    channels: dict[str, dict[str, Any]],
    streams: dict[str, list[dict[str, Any]]],
    pulled: dict[tuple[str, str], int],
) -> httpx.Response:
    err = _check_team_member(team, member, members)
    if err:
        return err
    out: list[dict[str, Any]] = []
    for cid, ch in channels.items():
        if member not in ch["members"]:
            continue
        marker = pulled.get((member, cid), 0)
        pending = [m for m in streams.get(cid, []) if m["seq"] > marker and m["from"] != member]
        with_other = next((m for m in ch["members"] if m != member), "") if len(ch["members"]) == 2 else ""
        out.append(
            {
                "id": cid,
                "members": ch["members"],
                "with": with_other,
                "description": members.get(with_other, {}).get("description", ""),
                "unread": len(pending),
                "direction": _ch_direction(ch, member),
                "can_send": _ch_can_send(ch, member),
            }
        )
    return httpx.Response(200, json={"team": team, "member": member, "channels": out})


def _reply_post(
    body: dict[str, Any],
    members: dict[str, Any],
    channels: dict[str, dict[str, Any]],
    streams: dict[str, list[dict[str, Any]]],
    seq_counter: list[int],
) -> httpx.Response:
    team, cid, sender, text = body["team"], body["channel"], body["from"], body["text"]
    err = _check_team_member(team, sender, members)
    if err:
        return err
    ch = channels.get(cid)
    if not ch or sender not in ch["members"]:
        own = [c["id"] for c in channels.values() if sender in c["members"]]
        return httpx.Response(422, json={"error": f"{cid!r} is not a channel of {sender!r}: use one of {own}"})
    if not _ch_can_send(ch, sender):
        allowed = ch.get("from") or ch.get("senders")
        return httpx.Response(422, json={"error": f"channel {cid!r} only carries messages from {allowed!r}"})
    seq_counter[0] += 1
    msg = {
        "seq": seq_counter[0],
        "channel": cid,
        "from": sender,
        "text": text,
        "sent": f"2026-01-01T00:00:{seq_counter[0]:02d}.000000Z",
    }
    streams.setdefault(cid, []).append(msg)
    recipients = [m for m in ch["members"] if m != sender]
    to = recipients[0] if len(recipients) == 1 else ",".join(recipients)
    return httpx.Response(200, json={"channel": cid, "seq": msg["seq"], "to": to, "recipients": recipients})


def _reply_pull(
    body: dict[str, Any],
    members: dict[str, Any],
    channels: dict[str, dict[str, Any]],
    streams: dict[str, list[dict[str, Any]]],
    pulled: dict[tuple[str, str], int],
) -> httpx.Response:
    team, member, cid, limit = body["team"], body["member"], body["channel"], body["limit"]
    err = _check_team_member(team, member, members)
    if err:
        return err
    ch = channels.get(cid)
    if not ch or member not in ch["members"]:
        own = [c["id"] for c in channels.values() if member in c["members"]]
        return httpx.Response(422, json={"error": f"{cid!r} is not a channel of {member!r}: use one of {own}"})
    marker = pulled.get((member, cid), 0)
    unpulled = [m for m in streams.get(cid, []) if m["seq"] > marker and m["from"] != member]
    batch = unpulled[:limit]
    if batch:
        pulled[(member, cid)] = batch[-1]["seq"]
    elif streams.get(cid):
        pulled[(member, cid)] = streams[cid][-1]["seq"]
    return httpx.Response(200, json={"channel": cid, "messages": batch, "remaining": len(unpulled) - len(batch)})


def fake_team_orchestrator(
    info: dict[str, Any] = TEAM_INFO,
    initial_messages: dict[str, list[dict[str, Any]]] | None = None,
    initial_pulled: dict[tuple[str, str], int] | None = None,
) -> tuple[factory.Orchestrator, dict[str, list[dict[str, Any]]]]:
    """Fake orchestrator HTTP server backing list_channels, send_message, and pull_messages."""
    streams: dict[str, list[dict[str, Any]]] = {k: list(v) for k, v in (initial_messages or {}).items()}
    pulled: dict[tuple[str, str], int] = dict(initial_pulled or {})
    seq_counter = [max((m["seq"] for msgs in streams.values() for m in msgs), default=0)]
    members = {m["name"]: m for m in info["members"]}
    channels = {c["id"]: c for c in info["channels"]}

    def handle(request: httpx.Request) -> httpx.Response:
        path = request.url.path
        if path == "/internal/teams/channels":
            return _reply_channels(
                request.url.params.get("team", ""),
                request.url.params.get("member", ""),
                members,
                channels,
                streams,
                pulled,
            )
        body: dict[str, Any] = json.loads(request.content.decode()) if request.content else {}
        if path == "/api/teams/messages":
            return _reply_post(body, members, channels, streams, seq_counter)
        if path == "/internal/teams/pull":
            return _reply_pull(body, members, channels, streams, pulled)
        return httpx.Response(404, json={"error": "not found"})

    return factory.Orchestrator("http://orchestrator", transport=httpx.MockTransport(handle)), streams


def test_send_message_and_pull_messages_via_orchestrator(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    orch, streams = fake_team_orchestrator()
    monkeypatch.setattr(tools, "orchestrator", orch)
    assert tools.send_message(TEAM, "lead", "coder--lead", "Write main.py") == {
        "channel": "coder--lead",
        "seq": 1,
        "to": "coder",
        "recipients": ["coder"],
    }
    assert tools.send_message(TEAM, "coder", "coder--lead", "Done") == {
        "channel": "coder--lead",
        "seq": 2,
        "to": "lead",
        "recipients": ["lead"],
    }
    assert tools.send_message(TEAM, "coder", "coder--lead", "Tested") == {
        "channel": "coder--lead",
        "seq": 3,
        "to": "lead",
        "recipients": ["lead"],
    }
    assert len(streams["coder--lead"]) == 3
    pulled = tools.pull_messages(TEAM, "lead", "coder--lead", limit=1)
    assert [m["text"] for m in pulled["messages"]] == ["Done"]
    assert pulled["remaining"] == 1
    pulled_rest = tools.pull_messages(TEAM, "lead", "coder--lead", limit=10)
    assert [m["text"] for m in pulled_rest["messages"]] == ["Tested"]
    assert pulled_rest["remaining"] == 0
    assert tools.pull_messages(TEAM, "lead", "coder--lead") == {"channel": "coder--lead", "messages": [], "remaining": 0}


@pytest.mark.parametrize("text", ["", "  \n", "x" * 100001])
def test_send_message_refuses_empty_and_oversized_text(tools: ModuleType, monkeypatch: pytest.MonkeyPatch, text: str) -> None:
    orch, streams = fake_team_orchestrator()
    monkeypatch.setattr(tools, "orchestrator", orch)
    with pytest.raises(ValueError, match="text"):
        tools.send_message(TEAM, "lead", "coder--lead", text)
    assert "coder--lead" not in streams
    assert tools.send_message(TEAM, "lead", "coder--lead", "x" * 100000)["seq"] == 1


def test_team_tools_refuse_unknown_member_and_foreign_channel(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    store, blobs = fake_team_store({"files/main.py": "x"})
    orch, streams = fake_team_orchestrator()
    monkeypatch.setattr(tools, "blobstore", store)
    monkeypatch.setattr(tools, "orchestrator", orch)
    before = dict(blobs)
    for call in (
        lambda: tools.list_channels(TEAM, "ghost"),
        lambda: tools.send_message(TEAM, "ghost", "coder--lead", "hi"),
        lambda: tools.pull_messages(TEAM, "ghost", "coder--lead"),
        lambda: tools.finish_team(TEAM, "ghost", ["main.py"], "done"),
        # "workflow" is on a channel but is not a member.
        lambda: tools.send_message(TEAM, "workflow", "lead--workflow", "hi"),
    ):
        with pytest.raises(ValueError, match="not a member of this team.*'lead', 'coder', 'tester'"):
            call()
    for call in (
        lambda: tools.send_message(TEAM, "coder", "lead--tester", "hi"),
        lambda: tools.pull_messages(TEAM, "coder", "lead--tester"),
        lambda: tools.send_message(TEAM, "coder", "coder--tester", "hi"),
        lambda: tools.pull_messages(TEAM, "coder", "../team"),
    ):
        with pytest.raises(ValueError, match=r"not a channel of 'coder': use one of \['coder--lead'\]"):
            call()
    assert blobs == before
    assert streams == {}


@pytest.mark.parametrize(
    "team",
    ["", "teams", "teams/t1", "teams/t1/", "teams//build", "teams/../build", "teams/t1/build\n", "user-sessions/t1/build", "runs/t1/build"],
)
def test_team_tools_reject_invalid_team(tools: ModuleType, monkeypatch: pytest.MonkeyPatch, team: str) -> None:
    store, blobs = fake_team_store({})
    orch, _ = fake_team_orchestrator()
    monkeypatch.setattr(tools, "blobstore", store)
    monkeypatch.setattr(tools, "orchestrator", orch)
    before = dict(blobs)
    for call in (
        lambda: tools.list_channels(team, "lead"),
        lambda: tools.send_message(team, "lead", "coder--lead", "hi"),
        lambda: tools.pull_messages(team, "lead", "coder--lead"),
        lambda: tools.finish_team(team, "lead", ["main.py"], "done"),
    ):
        with pytest.raises(ValueError, match="invalid team"):
            call()
    assert blobs == before


def test_team_tools_report_a_team_that_does_not_exist(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    orch, _ = fake_team_orchestrator()
    monkeypatch.setattr(tools, "orchestrator", orch)
    with pytest.raises(ValueError, match="does not exist"):
        tools.list_channels("teams/t1/other", "lead")


def test_list_channels_counts_unpulled_messages(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    orch, _ = fake_team_orchestrator(
        initial_messages={
            "coder--lead": [
                {"seq": 1, "from": "lead", "text": "a"},
                {"seq": 2, "from": "coder", "text": "b"},
                {"seq": 3, "from": "coder", "text": "c"},
                {"seq": 4, "from": "lead", "text": "d"},
                {"seq": 5, "from": "coder", "text": "e"},
            ],
            "lead--workflow": [{"seq": 6, "from": "workflow", "text": "task"}],
        },
        initial_pulled={("lead", "coder--lead"): 2},
    )
    monkeypatch.setattr(tools, "orchestrator", orch)
    assert tools.list_channels(TEAM, "lead") == {
        "team": TEAM,
        "member": "lead",
        "channels": [
            {
                "id": "coder--lead",
                "members": ["coder", "lead"],
                "with": "coder",
                "description": "Writes the code.",
                "unread": 2,
                "direction": "both",
                "can_send": True,
            },
            {
                "id": "lead--tester",
                "members": ["lead", "tester"],
                "with": "tester",
                "description": "Writes the tests.",
                "unread": 0,
                "direction": "both",
                "can_send": True,
            },
            {
                "id": "lead--workflow",
                "members": ["lead", "workflow"],
                "with": "workflow",
                "description": "",
                "unread": 1,
                "direction": "both",
                "can_send": True,
            },
        ],
    }
    assert tools.list_channels(TEAM, "coder")["channels"][0]["unread"] == 2


def test_pull_messages_validates_limit(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    orch, _ = fake_team_orchestrator()
    monkeypatch.setattr(tools, "orchestrator", orch)
    for bad in (0, -1, 101, True):
        with pytest.raises(ValueError, match="limit"):
            tools.pull_messages(TEAM, "lead", "coder--lead", limit=bad)  # type: ignore[arg-type]


def test_finish_team_writes_finished_json(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    store, blobs = fake_team_store({"files/main.py": "x", "files/test_main.py": "y"})
    monkeypatch.setattr(tools, "blobstore", store)
    result = tools.finish_team(TEAM, "lead", ["main.py", "test_main.py"], "Calculator with tests.")
    assert isinstance(result, str) and "main.py, test_main.py" in result
    finished = json.loads(blobs[f"{TEAM}/finished.json"])
    assert set(finished) == {"summary", "files", "finished_at"}
    assert finished["summary"] == "Calculator with tests."
    assert finished["files"] == ["main.py", "test_main.py"]
    assert tools.re.fullmatch(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{6}Z", finished["finished_at"])
    assert store.creators[f"{TEAM}/finished.json"] == ("tool-gateway", "t1")


def test_finish_team_refusals(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    store, blobs = fake_team_store({"files/main.py": "x"})
    monkeypatch.setattr(tools, "blobstore", store)
    with pytest.raises(ValueError, match="only the lead 'lead' can finish"):
        tools.finish_team(TEAM, "coder", ["main.py"], "done")
    with pytest.raises(ValueError, match="files is empty"):
        tools.finish_team(TEAM, "lead", [], "done")
    with pytest.raises(ValueError, match=r"do not exist in the workspace: \['missing.py'\]. Existing files: \['main.py'\]"):
        tools.finish_team(TEAM, "lead", ["main.py", "missing.py"], "done")
    with pytest.raises(ValueError, match="invalid file name"):
        tools.finish_team(TEAM, "lead", ["../team.json"], "done")
    assert f"{TEAM}/finished.json" not in blobs


def test_session_file_tools_accept_a_team_workspace(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    store, blobs = fake_team_store({"files/notes.md": "plan\n", "files/image.png": "x"})
    monkeypatch.setattr(tools, "blobstore", store)
    assert tools.write_session_file(TEAM, "main.py", "print(1)\n") == f"{TEAM}/files/main.py"
    assert blobs[f"{TEAM}/files/main.py"] == "print(1)\n"
    assert store.creators[f"{TEAM}/files/main.py"] == ("tool-gateway", "t1")
    assert tools.list_session_files(TEAM) == {
        "session": TEAM,
        "files": [{"name": "notes.md", "size": 5}, {"name": "main.py", "size": 9}],
    }
    assert tools.read_session_file(TEAM, "main.py") == "     1\tprint(1)"
    assert tools.search_session_files(TEAM, "print")["matches"] == [{"file": "main.py", "line": 1, "text": "print(1)"}]
    assert tools.search_session_files(TEAM, "plan", "notes.md")["matches"][0]["file"] == "notes.md"


@pytest.mark.parametrize(
    "extension",
    [
        "md",
        "txt",
        "json",
        "py",
        "go",
        "js",
        "ts",
        "tsx",
        "jsx",
        "java",
        "kt",
        "rs",
        "c",
        "h",
        "cpp",
        "cs",
        "rb",
        "php",
        "sh",
        "sql",
        "html",
        "css",
        "yaml",
        "yml",
        "toml",
        "xml",
    ],
)
def test_team_workspace_extensions(tools: ModuleType, monkeypatch: pytest.MonkeyPatch, extension: str) -> None:
    store, _ = fake_team_store({})
    monkeypatch.setattr(tools, "blobstore", store)
    assert tools.write_session_file(TEAM, f"a.{extension}", "x") == f"{TEAM}/files/a.{extension}"
    if extension not in ("md", "txt", "json"):
        with pytest.raises(ValueError, match="invalid file name"):
            tools.write_session_file(SESSION, f"a.{extension}", "x")


@pytest.mark.parametrize("name", ["", "a", "a.png", "a.exe", ".hidden.py", "../a.py", "sub/a.py", "a b.py", "a.PY", "a.py\n"])
def test_team_workspace_rejects_invalid_file_name(tools: ModuleType, monkeypatch: pytest.MonkeyPatch, name: str) -> None:
    store, blobs = fake_team_store({})
    monkeypatch.setattr(tools, "blobstore", store)
    before = dict(blobs)
    with pytest.raises(ValueError, match="invalid file name"):
        tools.read_session_file(TEAM, name)
    with pytest.raises(ValueError, match="invalid file name"):
        tools.write_session_file(TEAM, name, "x")
    assert blobs == before


@pytest.mark.parametrize("team", ["teams/t1", "teams/t1/", "teams/../build", "teams/t1/build\n"])
def test_session_file_tools_reject_invalid_team_path(tools: ModuleType, monkeypatch: pytest.MonkeyPatch, team: str) -> None:
    store, blobs = fake_team_store({})
    monkeypatch.setattr(tools, "blobstore", store)
    before = dict(blobs)
    for call in (
        lambda: tools.list_session_files(team),
        lambda: tools.read_session_file(team, "a.py"),
        lambda: tools.write_session_file(team, "a.py", "x"),
    ):
        with pytest.raises(ValueError, match="invalid (team|session)"):
            call()
    assert blobs == before


def test_a_one_way_channel_refuses_the_receiver_as_sender(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    channels = [{"id": "coder--lead", "members": ["coder", "lead"], "from": "lead", "senders": ["lead"]}]
    orch, streams = fake_team_orchestrator(info={**TEAM_INFO, "channels": channels})
    monkeypatch.setattr(tools, "orchestrator", orch)
    assert tools.send_message(TEAM, "lead", "coder--lead", "Write main.py")["to"] == "coder"
    with pytest.raises(ValueError, match="only carries messages from"):
        tools.send_message(TEAM, "coder", "coder--lead", "Done")
    assert len(streams["coder--lead"]) == 1
    assert [c["direction"] for c in tools.list_channels(TEAM, "lead")["channels"]] == ["send"]
    assert [c["direction"] for c in tools.list_channels(TEAM, "coder")["channels"]] == ["receive"]


def test_list_channels_names_a_two_way_channel_both(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    orch, _ = fake_team_orchestrator()
    monkeypatch.setattr(tools, "orchestrator", orch)
    assert {c["direction"] for c in tools.list_channels(TEAM, "lead")["channels"]} == {"both"}


def test_shutdown_run_and_stop_devpod_tools(tools: ModuleType, monkeypatch: pytest.MonkeyPatch) -> None:
    calls: list[tuple[str, str, dict[str, Any]]] = []
    trace = "5a13a94f78a14b72be7888278806b594"

    def orch_handler(request: httpx.Request) -> httpx.Response:
        body = json.loads(request.content or b"{}")
        calls.append((request.method, request.url.path, body))
        return httpx.Response(202, json={"ok": True, "trace_id": trace, **body})

    def conn_handler(request: httpx.Request) -> httpx.Response:
        calls.append((request.method, request.url.path, {}))
        if request.url.path == "/api/devpods/pod-gone":
            return httpx.Response(404, json={"error": "not found"})
        return httpx.Response(204)

    monkeypatch.setattr(tools, "orchestrator", factory.Orchestrator("http://orchestrator", httpx.MockTransport(orch_handler)))
    monkeypatch.setattr(tools, "connectors", factory.Connectors("http://connectors", httpx.MockTransport(conn_handler)))

    coop = tools.shutdown_run(trace_id=trace, reason="done")
    assert coop["ok"] is True and calls[-1] == ("POST", f"/api/runs/{trace}/shutdown", {"mode": "cooperative", "reason": "done"})

    forced = tools.shutdown_run(trace_id=trace, mode="forced", step="worker")
    assert forced["ok"] is True and calls[-1] == ("POST", f"/api/runs/{trace}/steps/worker/shutdown", {"mode": "forced"})

    with pytest.raises(ValueError, match="32 lowercase hex"):
        tools.shutdown_run(trace_id="bad-trace")
    with pytest.raises(ValueError, match="mode"):
        tools.shutdown_run(trace_id=trace, mode="gentle")

    assert tools.stop_devpod("pod-1") == {"pod": "pod-1", "stopped": True}
    assert tools.stop_devpod("pod-gone") == {"pod": "pod-gone", "stopped": True, "already_gone": True}
    with pytest.raises(ValueError, match="dev pod"):
        tools.stop_devpod("bad/pod")
