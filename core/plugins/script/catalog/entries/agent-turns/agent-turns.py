#!/usr/bin/env python3
"""Reports the main agent's turns to moca (github.com/rossoctl/moca), so it frees an idle
sandbox sooner. When a session's state changes, it runs `mocactl sbx hint <kind>`:

  turn-start       the agent's next request: new user text, a tool result or a retry
  waiting-on-user  a response that ends in the agent's question tool
  turn-end         a final response with no tool call, or a stream the user stopped

It reads Anthropic Messages and Chat Completions responses, and never changes one.
"""

import json
import os
import queue
import re
import shutil
import subprocess
import threading
import time

from cortex import on, run

QUESTION_TOOLS = {"AskUserQuestion", "question"}  # Claude Code, OpenCode
# Stop reasons where the agent goes on: a tool call, or pause_turn, which the client continues.
_NOT_DONE = (None, "tool_use", "tool_calls", "function_call", "pause_turn")
_PATHS = ("/messages", "/chat/completions")
_MOCACTL_DIRS = ("~/.local/bin", "/opt/homebrew/bin", "/usr/local/bin")
_MAX_SESSIONS = 1000
_MAX_AGE = 10  # seconds a hint stays worth sending, from when it was queued

_requests = {}  # session id -> its latest main-agent request's id
_states = {}  # session id -> the last kind reported
_queue = queue.Queue(maxsize=64)
_worker = None


def agent_dir(flow):
    """The agent process's working directory, which Cortex reads from the kernel, never
    from the prompt; None when Cortex does not know the process."""
    return flow.cwd if flow.cwd and os.path.isabs(flow.cwd) else None


def response_kind(response):
    """turn-end, waiting-on-user, or None while the agent goes on or the response says
    nothing certain: from its events when it streamed, else from its body."""
    if response.truncated or (response.status != 200 and not response.interrupted):
        return None
    tools, stop, finished = [], None, False
    for data in _payloads(response):
        if not isinstance(data, dict):
            continue
        if data.get("type") == "error" or data.get("error"):
            return None  # the agent retries
        if isinstance(data.get("choices"), list):  # Chat Completions: a chunk, or the whole body
            for choice in data["choices"]:
                if not isinstance(choice, dict):
                    continue
                part = choice.get("delta") or choice.get("message") or {}
                calls = part.get("tool_calls") if isinstance(part, dict) else None
                for call in calls or []:
                    if isinstance(call, dict) and isinstance(call.get("function"), dict):
                        tools.append(call["function"].get("name"))
                if choice.get("finish_reason"):
                    stop, finished = choice["finish_reason"], True
            continue
        kind = data.get("type")
        if kind == "content_block_start" and isinstance(data.get("content_block"), dict):
            if data["content_block"].get("type") == "tool_use":
                tools.append(data["content_block"].get("name"))
        elif kind == "message_delta" and isinstance(data.get("delta"), dict):
            stop = data["delta"].get("stop_reason") or stop
        elif kind == "message_stop":
            finished = True
        elif kind == "message":  # an Anthropic JSON body
            blocks = data.get("content") if isinstance(data.get("content"), list) else []
            tools += [b.get("name") for b in blocks if isinstance(b, dict) and b.get("type") == "tool_use"]
            stop, finished = data.get("stop_reason"), True
    tools = [t for t in tools if t]  # later chunks of a streamed call carry no name
    if not finished:
        return "turn-end" if response.interrupted else None  # the user stopped the agent
    if QUESTION_TOOLS.intersection(tools):
        return "waiting-on-user"
    if tools or stop in _NOT_DONE:
        return None
    return "turn-end"


def _payloads(response):
    """Each event's data, parsed when it is JSON: a relayed stream's frames, the data:
    lines of a stream Cortex held back, or a JSON body."""
    if response.streamed:
        texts = response.frames
    else:
        body = response.body or ""
        ctype = (response.headers.get("content-type") or "").lower()
        if "text/event-stream" in ctype or body.lstrip().startswith(("data:", "event:")):
            texts = [_event_data(e) for e in re.split(r"\r?\n\r?\n", body)]
            texts = [t for t in texts if t is not None]
        else:
            texts = [body]
    for text in texts:
        try:
            yield json.loads(text)
        except ValueError:
            yield text.strip()


def _event_data(event):
    """An SSE event's data: its data: lines joined by newlines, or None when it has none."""
    lines = [line[5:].removeprefix(" ") for line in event.splitlines() if line.startswith("data:")]
    return "\n".join(lines) if lines else None


def mocactl():
    """mocactl's path: on PATH, or in a directory a service's short PATH leaves out."""
    found = shutil.which("mocactl")
    if found:
        return found
    for d in _MOCACTL_DIRS:
        path = os.path.join(os.path.expanduser(d), "mocactl")
        if os.access(path, os.X_OK):
            return path
    return None


def _remember(table, session, value):
    if session not in table and len(table) >= _MAX_SESSIONS:
        table.pop(next(iter(table)))
    table[session] = value


def report(session, kind, cwd):
    """Queues `mocactl sbx hint <kind>`, run in cwd, when the session's state changes.
    Nothing is queued without mocactl, the directory, or room in the queue."""
    if _states.get(session) == kind:
        return False
    exe = mocactl()
    if not cwd or not os.path.isdir(cwd) or not exe:
        return False
    try:
        _queue.put_nowait(([exe, "sbx", "hint", kind], cwd, _now()))
    except queue.Full:
        return False
    _remember(_states, session, kind)
    _start_worker()
    return True


def _start_worker():
    global _worker
    if _worker is None:
        _worker = threading.Thread(target=_work, daemon=True)
        _worker.start()


def _work():
    """Runs the queued hints one at a time, so they reach moca in the order they happened."""
    while True:
        item = _queue.get()
        try:
            _deliver(*item)
        finally:
            _queue.task_done()


def _now():
    return time.monotonic()


def _deliver(argv, cwd, queued):
    """Sends a hint with the time it has left; one that waited too long is out of date."""
    left = _MAX_AGE - (_now() - queued)
    if left > 0:
        send(argv, cwd, left)


def send(argv, cwd, timeout):
    try:
        subprocess.run(
            argv,
            cwd=cwd,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            start_new_session=True,
            timeout=timeout,
        )
    except (OSError, subprocess.SubprocessError):
        pass


def _watched(flow):
    """Whether a flow is the main agent's call to a model API the script reads."""
    return bool(flow.session and flow.main_turn and flow.path and flow.path.endswith(_PATHS))


@on.request
def request(flow):
    if not _watched(flow):
        return
    _remember(_requests, flow.session, flow.request_id)
    if report(flow.session, "turn-start", agent_dir(flow)):
        flow.record("observe", "hint", kind="turn-start")


@on.response
def response(flow):
    if not _watched(flow) or _requests.get(flow.session, flow.request_id) != flow.request_id:
        return  # a response to a request the agent has since replaced
    kind = response_kind(flow.response)
    if kind and report(flow.session, kind, agent_dir(flow)):
        flow.record("observe", "hint", kind=kind)


run()
