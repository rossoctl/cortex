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

from cortex import on, run

QUESTION_TOOLS = {"AskUserQuestion", "question"}  # Claude Code, OpenCode
# Stop reasons where the agent goes on: a tool call, or pause_turn, which the client continues.
_NOT_DONE = (None, "tool_use", "tool_calls", "function_call", "pause_turn")
_PATHS = ("/messages", "/chat/completions")
# The agents' environment lines: Claude Code's " - Primary working directory: X (was Y)",
# and the "  Working directory: X" in OpenCode's <env> block.
_CLAUDE_CODE_WORKDIR = re.compile(r"^[ \t]*-[ \t]+Primary working directory:[ \t]*(\S[^\n]*?)[ \t]*$", re.M)
_OPENCODE_ENV = re.compile(r"<env>(.*?)</env>", re.S)
_OPENCODE_WORKDIR = re.compile(r"^[ \t]*Working directory:[ \t]*(\S[^\n]*?)[ \t]*$", re.M)
_WAS = re.compile(r"^(.+?) \(was (.+)\)$")
_MOCACTL_DIRS = ("~/.local/bin", "/opt/homebrew/bin", "/usr/local/bin")
_MAX_SESSIONS = 1000
_HINT_TIMEOUT = 10  # seconds

_workdirs = {}  # session id -> the working directory its system prompt names
_states = {}  # session id -> the last kind reported
_queue = queue.Queue(maxsize=64)
_worker = None


def workdir(inference):
    """The directory the system prompt's environment line names, or None; for a Claude
    Code session that moved ("X (was Y)"), the one it started in, where `sbx mcp` runs."""
    for message in (inference or {}).get("messages") or []:
        if not isinstance(message, dict) or message.get("role") not in ("system", "developer"):
            continue
        content = message.get("content")
        if not isinstance(content, str):
            continue
        found = _CLAUDE_CODE_WORKDIR.search(content)
        if not found:
            env = _OPENCODE_ENV.search(content)
            found = env and _OPENCODE_WORKDIR.search(env.group(1))
        if found:
            path = found.group(1)
            moved = _WAS.match(path)
            path = moved.group(2) if moved else path
            return path if os.path.isabs(path) else None
    return None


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
            texts = [line[5:].strip() for line in body.splitlines() if line.startswith("data:")]
        else:
            texts = [body]
    for text in texts:
        try:
            yield json.loads(text)
        except ValueError:
            yield text.strip()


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


def report(session, kind):
    """Queues `mocactl sbx hint <kind>` for the session when its state changes. Nothing
    is queued without mocactl, a directory to run it in, or room in the queue."""
    if _states.get(session) == kind:
        return False
    cwd, exe = _workdirs.get(session), mocactl()
    if not cwd or not os.path.isdir(cwd) or not exe:
        return False
    try:
        _queue.put_nowait(([exe, "sbx", "hint", kind], cwd))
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
        argv, cwd = _queue.get()
        try:
            send(argv, cwd)
        finally:
            _queue.task_done()


def send(argv, cwd):
    try:
        subprocess.run(
            argv,
            cwd=cwd,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            start_new_session=True,
            timeout=_HINT_TIMEOUT,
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
    if flow.session not in _workdirs:  # the inference is the whole conversation: read it once
        inference = flow.inference or {}
        found = workdir(inference)
        messages = inference.get("messages") or []
        if found or any(isinstance(m, dict) and m.get("role") in ("system", "developer") for m in messages):
            _remember(_workdirs, flow.session, found)  # None: its system prompt names none
    if report(flow.session, "turn-start"):
        flow.record("observe", "hint", kind="turn-start")


@on.response
def response(flow):
    if not _watched(flow):
        return
    kind = response_kind(flow.response)
    if kind and report(flow.session, kind):
        flow.record("observe", "hint", kind=kind)


run()
