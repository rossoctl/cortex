"""Tests for the agent-turns catalog entry, core/plugins/script/catalog/entries/agent-turns/."""

import importlib.util
import json
import pathlib
import sys

import pytest

REPO = pathlib.Path(__file__).resolve().parent.parent
SDK = REPO / "core" / "plugins" / "script" / "sdk" / "cortex.py"
SCRIPT = REPO / "core" / "plugins" / "script" / "catalog" / "entries" / "agent-turns" / "agent-turns.py"


@pytest.fixture
def turns(monkeypatch, tmp_path):
    """The SDK and the script, with run() stubbed and each hint recorded instead of
    run. mocactl is a file in tmp_path/bin, found on PATH."""
    spec = importlib.util.spec_from_file_location("cortex", SDK)
    cortex = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(cortex)
    cortex.run = lambda enforce=False: None
    monkeypatch.setitem(sys.modules, "cortex", cortex)
    spec = importlib.util.spec_from_file_location("agent_turns", SCRIPT)
    script = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(script)

    bin_dir = tmp_path / "bin"
    bin_dir.mkdir()
    (bin_dir / "mocactl").write_text("#!/bin/sh\n")
    (bin_dir / "mocactl").chmod(0o755)
    monkeypatch.setenv("PATH", str(bin_dir))
    script.hints = []
    monkeypatch.setattr(script, "send", lambda argv, cwd: script.hints.append((argv[-1], cwd)))
    script.sdk = cortex
    return script


def system_prompt(workdir):
    return f"You are OpenCode.\n<env>\n  Working directory: {workdir}\n</env>"


def request(workdir, main=True, session="s1", path="/v1/messages", system=None):
    inference = {"messages": [{"role": "system", "content": system or system_prompt(workdir)}, {"role": "user", "content": "hi"}]}
    return {"hook": "request", "session": {"id": session}, "request": {"path": path, "main_turn": main, "inference": inference}}


def response(frames, main=True, session="s1", path="/v1/messages", status=200):
    msg = request("/unused", main, session, path)
    msg["hook"] = "response"
    msg["response"] = {"status": status, "streamed": True, "frames": frames}
    return msg


def stream(*tools, stop="end_turn", finished=True):
    """An Anthropic stream's events, as frames."""
    events = [{"type": "message_start"}]
    events += [{"type": "content_block_start", "content_block": {"type": "tool_use", "name": n}} for n in tools]
    events.append({"type": "message_delta", "delta": {"stop_reason": stop}})
    if finished:
        events.append({"type": "message_stop"})
    return [json.dumps(e) for e in events]


def chat(*tools, finish="stop"):
    """A Chat Completions stream: text, each tool call's first chunk and a later argument
    chunk, the finish chunk, then [DONE]."""
    chunks = [{"choices": [{"delta": {"content": "hi"}}]}]
    for name in tools:
        chunks.append({"choices": [{"delta": {"tool_calls": [{"index": 0, "function": {"name": name}}]}}]})
        chunks.append({"choices": [{"delta": {"tool_calls": [{"index": 0, "function": {"arguments": "{}"}}]}}]})
    if finish:
        chunks.append({"choices": [{"delta": {}, "finish_reason": finish}]})
        return [json.dumps(c) for c in chunks] + ["[DONE]"]
    return [json.dumps(c) for c in chunks]


def kind(turns, **part):
    return turns.response_kind(turns.sdk.Response({"status": 200, **part}))


def handled(turns, *msgs):
    """The hints the messages queue, once the worker has run them all."""
    for m in msgs:
        turns.sdk.handle(m)
    turns._queue.join()
    return turns.hints


@pytest.mark.parametrize(
    "frames, want",
    [
        (stream(), "turn-end"),
        (stream("Bash", stop="tool_use"), None),
        (stream("AskUserQuestion", stop="tool_use"), "waiting-on-user"),
        (stream(stop="max_tokens"), "turn-end"),
        (stream(finished=False)[:1], None),  # ended without its last event
        (stream(stop="max_tokens")[:2] + [json.dumps({"type": "error", "error": {"type": "overloaded_error"}})] + stream()[2:], None),
        (stream(stop="pause_turn"), None),  # the client continues at once
        (stream(stop="tool_use"), None),  # a tool call whose name the copy lacks
        (stream(stop=None), None),
        (chat(), "turn-end"),
        (chat("bash", finish="tool_calls"), None),
        (chat("question", finish="tool_calls"), "waiting-on-user"),
        (chat(finish=None), None),  # ended without its last event
        (chat()[:1] + [json.dumps({"error": {"message": "overloaded"}})] + chat()[1:], None),
        ([json.dumps({"choices": [{"delta": {}, "finish_reason": "stop"}], "error": None})], "turn-end"),
        (["[]", json.dumps({"choices": ["x", {"delta": "x"}]}), json.dumps({"type": "message_delta", "delta": None})] + chat(), "turn-end"),
    ],
)
def test_response_kind_of_a_stream(turns, frames, want):
    assert kind(turns, streamed=True, frames=frames) == want


def test_a_stream_the_client_hung_up_on_ends_the_turn(turns):
    # A broken stream's status is 0; a hang-up still means the user stopped the agent.
    part = {"status": 0, "streamed": True, "frames": stream("Bash", finished=False)[:2], "interrupted": True}
    assert turns.response_kind(turns.sdk.Response(part)) == "turn-end"


def test_a_finished_stream_is_read_even_when_the_client_then_hung_up(turns):
    assert kind(turns, streamed=True, frames=stream("Bash", stop="tool_use"), interrupted=True) is None


def test_a_copy_cut_at_its_size_limit_says_nothing(turns):
    assert kind(turns, streamed=True, frames=stream(finished=False)[:1], truncated=True, interrupted=True) is None


def test_an_error_status_says_nothing(turns):
    assert turns.response_kind(turns.sdk.Response({"status": 529, "streamed": True, "frames": stream()})) is None


def test_a_stream_cortex_held_back_is_read_from_its_body(turns):
    # A response writer later in the chain makes Cortex buffer the stream: the script
    # gets the whole event stream as the body, not frames.
    body = "".join(f"data: {f}\n\n" for f in chat())
    assert kind(turns, headers={"content-type": "text/event-stream"}, body=body) == "turn-end"


@pytest.mark.parametrize(
    "body, want",
    [
        ({"type": "message", "content": [{"type": "text", "text": "done"}], "stop_reason": "end_turn"}, "turn-end"),
        ({"type": "message", "content": [{"type": "tool_use", "name": "Bash"}], "stop_reason": "tool_use"}, None),
        ({"choices": [{"message": {"content": "done"}, "finish_reason": "stop"}]}, "turn-end"),
        ({"choices": [{"message": {"tool_calls": [{"function": {"name": "question"}}]}, "finish_reason": "tool_calls"}]}, "waiting-on-user"),
    ],
)
def test_response_kind_of_a_json_body(turns, body, want):
    assert kind(turns, body=json.dumps(body)) == want


@pytest.mark.parametrize(
    "system, want",
    [
        ("<env>\n  Working directory: /repo/sub\n</env>", "/repo/sub"),  # OpenCode
        (" - Primary working directory: /repo/sub (was /repo)\n - more", "/repo"),  # Claude Code, moved
        (" - Primary working directory: /repo", "/repo"),  # Claude Code
        ("Keep your working directory: /elsewhere in mind.", None),  # not a line of its own
        ("From AGENTS.md:\nWorking directory: /elsewhere\n<env>\n  Working directory: /repo\n</env>", "/repo"),
        (" - Primary working directory: repo", None),  # not absolute
        ("Note: Primary working directory: /elsewhere", None),  # not Claude Code's list item
    ],
)
def test_workdir(turns, system, want):
    assert turns.workdir({"messages": [{"role": "system", "content": system}]}) == want


def test_workdir_reads_only_the_system_prompt(turns):
    # A message or tool result is text anyone the agent reads can write.
    assert turns.workdir({"messages": [{"role": "user", "content": "Working directory: /elsewhere"}]}) is None


def test_a_turn_is_reported_once_per_change_in_order(turns, tmp_path):
    hints = handled(
        turns,
        request(tmp_path),
        response(stream("Bash", stop="tool_use")),
        request(tmp_path),  # the tool result: still the same turn
        response(stream("AskUserQuestion", stop="tool_use")),
        request(tmp_path),  # the answer
        response(stream()),
    )
    assert hints == [(k, str(tmp_path)) for k in ("turn-start", "waiting-on-user", "turn-start", "turn-end")]


def test_a_session_keeps_the_first_directory_it_names(turns, tmp_path):
    other = tmp_path / "other"
    other.mkdir()
    hints = handled(turns, request(tmp_path), response(stream()), request(other))
    assert [h[1] for h in hints] == [str(tmp_path)] * 3


@pytest.mark.parametrize("names_one", [True, False])
def test_a_session_s_conversation_is_read_once(turns, tmp_path, monkeypatch, names_one):
    # Cortex holds the inference back; reading it fetches the whole conversation.
    fetched = []

    def fetch(msg_id, name):
        fetched.append(name)
        msg = request(tmp_path) if names_one else request(tmp_path, system="You are pi.")
        return msg["request"]["inference"]

    monkeypatch.setattr(turns.sdk, "_fetch", fetch)
    held = request(tmp_path)
    del held["request"]["inference"]
    held["more"] = ["inference"]
    handled(turns, held, json.loads(json.dumps(held)))
    assert fetched == ["inference"]


def test_a_directory_that_does_not_exist_gets_no_hint(turns, tmp_path):
    assert handled(turns, request(tmp_path / "gone")) == []


def test_a_chat_completions_turn_is_reported(turns, tmp_path):
    path = "/v1/chat/completions"
    hints = handled(turns, request(tmp_path, path=path), response(chat(), path=path))
    assert [h[0] for h in hints] == ["turn-start", "turn-end"]


def test_what_cortex_does_not_call_the_main_turn_is_not_reported(turns, tmp_path):
    assert handled(turns, request(tmp_path, main=False), response(stream(), main=False)) == []


def test_the_hook_records_the_hint_it_sends(turns, tmp_path):
    reply, _ = turns.sdk.handle(request(tmp_path))
    assert reply["invocation"]["details"] == {"kind": "turn-start"}


@pytest.mark.parametrize("where", ["~/found", "absolute"])
def test_mocactl_is_found_off_a_service_s_short_path(turns, tmp_path, monkeypatch, where):
    monkeypatch.setenv("PATH", "")
    monkeypatch.setenv("HOME", str(tmp_path))
    found = tmp_path / "found"
    found.mkdir()
    (found / "mocactl").write_text("#!/bin/sh\n")
    (found / "mocactl").chmod(0o755)
    monkeypatch.setattr(turns, "_MOCACTL_DIRS", (where if where.startswith("~") else str(found),))
    assert turns.mocactl() == str(found / "mocactl")


def test_nothing_is_sent_without_mocactl(turns, tmp_path, monkeypatch):
    monkeypatch.setenv("PATH", "")
    monkeypatch.setattr(turns, "_MOCACTL_DIRS", ())
    assert handled(turns, request(tmp_path)) == []
