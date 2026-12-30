# Script plugins

Customize the Cortex running on your laptop with a small script, without
writing a Go plugin or rebuilding anything. A script can read, change or block
each request the agent sends and each response it gets back, and keeps its own
state between them.

Go plugins remain the way to build anything permanent, shared, or on the hot
path. To write one, read [`plugin-tutorial.md`](plugin-tutorial.md) first,
then [`plugin-reference.md`](plugin-reference.md). Script plugins are for the
quick, personal customization.

## Write one

Put an executable file in `~/.cortex/plugins/`:

```python
#!/usr/bin/env python3
# ~/.cortex/plugins/10-secrets.py
import re
from cortex import on, run

SECRETS = re.compile(r"\bAKIA[0-9A-Z]{16}\b|\bgh[pousr]_[A-Za-z0-9]{36,}\b")

@on.request
def mask(flow):
    flow.replace_text(SECRETS, "[secret]")

@on.request
def no_force_push(flow):
    if "git push --force" in flow.latest_text:
        flow.deny("force-push needs a human")

run()                 # shadow mode: records what it would do, changes nothing
```

```sh
chmod +x ~/.cortex/plugins/10-secrets.py
```

Cortex starts it within a second, in **shadow mode**. That is the whole
installation: no config edit, no restart. `from cortex import ...` resolves to
`~/.cortex/plugins/_sdk/cortex.py`, which Cortex keeps up to date itself.

## Responses

A script can read every response, and change or block one:

```python
@on.response
def watch(flow):                       # read only
    if "BEGIN PRIVATE KEY" in flow.completion:
        print("the model wrote a key")

@on.response(rewrite=True)             # may change and block
def scrub(flow):
    flow.replace_text(r"\b[\w-]+\.corp\.internal\b", "[internal-host]")
```

`flow.completion` is the text the model wrote, joined from the whole response —
JSON or streamed, Anthropic or OpenAI chat. `flow.response` has `status`,
`headers`, `body`, `streamed` and, for a stream, `frames`. `interrupted` says
the client hung up on a stream that Cortex's forward proxy relayed as it
arrived, before the upstream finished it, as when the user stops the agent
mid-answer.

The two kinds cost different things:

- **`@on.response` keeps streaming.** The agent gets each token as it arrives,
  and the hook runs once the response is complete — after the agent has it.
  It can read and record; a deny is recorded as late, and an edit is refused.
- **`@on.response(rewrite=True)` holds responses back.** While a script that
  declares it is loaded, Cortex buffers every streamed response in its slot
  until it is complete, then runs the hook, then sends it — so the agent sees
  no output until the model has finished. That is the price of changing what it
  receives. A pattern split across two of the stream's chunks is still matched:
  each block's text is joined before the replacement and sent back as one chunk.

Response headers cannot be changed — by a script or by any Go plugin.

## Test it on what you already sent

Every request your agents sent is in a session Cortex recorded. Replay one
through the script before letting it touch anything:

```sh
PYTHONPATH=~/.cortex/plugins/_sdk ~/.cortex/plugins/10-secrets.py --replay <session-id>
```

```
#663  modify  ' paste `deploy with AKIAIOSFODNN7EXAMPLE please` i' -> ' paste `deploy with [secret] please` into Claude C'
replayed 305 requests: 217 modified, 0 denied, 0 errors, 88 unchanged
```

Session ids are in the viewer's sessions pane. Replay rebuilds each request from
the prompt text Cortex recorded, so it covers hooks that work on text —
`replace_text`, `latest_text`, `texts` — and not ones that depend on exact body
bytes or headers.

## Watch it, then turn it on

In the viewer each script has its own row on every request it ran on, named after
its file (`10-secrets.py` is `secrets`): `modify (shadow)` for an edit it would
have made, `deny (shadow)` for a request it would have blocked. Anything the
script `print`s appears on that row.

When it does what you want, change the last line to:

```python
run(enforce=True)
```

and save. Cortex restarts that one script; from the next request its edits and
denies apply.

## Turn it off

Delete the file, or rename it to start with `_` (`_10-secrets.py`). Cortex stops
it within a second.

## The `flow`

| | |
|---|---|
| `flow.session` | the session id |
| `flow.request_id` | this request's id, the same in its request and response hooks |
| `flow.project` | the repository root of the agent process that sent the request (`~/src/repo`), from process attribution; `None` without it |
| `flow.pid`, `flow.pid_start` | the id of the process holding the request's connection, and its start time as Cortex records it, so a reused id can be told apart; `None` without process attribution |
| `flow.cwd` | that process's working directory, as the kernel reports it; `None` without process attribution |
| `flow.host`, `flow.path`, `flow.method` | where the request is going |
| `flow.headers` | request headers, lower-case. Credentials (`authorization`, `x-api-key`, cookies) are never included |
| `flow.body`, `flow.json` | the body as text, and parsed (or `None`). Changes made to `flow.json` are not sent — call `flow.set_body(flow.json)` |
| `flow.texts` | every prompt text fragment: system prompt, messages, tool results |
| `flow.latest_text` | the newest user message only |
| `flow.inference` | what Cortex's parser found: `model`, `tools`, `messages`, … |
| `flow.main_turn` | whether this is the main agent's turn, as Cortex decides it: not a subagent, a teammate, or a side call such as a title or a suggestion; always false under `--replay` |
| `flow.replace_text(pattern, repl)` | rewrite every prompt text fragment; returns how many changed |
| `flow.set_body(body)` | replace the body outright |
| `flow.set_header(name, value)`, `flow.remove_header(name)` | edit headers |
| `flow.deny(reason, status=403)` | block the request |
| `flow.record(action, reason, **details)` | say what the hook did, for its row |

`replace_text` and `texts` understand Anthropic Messages, OpenAI Chat
Completions and OpenAI Responses bodies. Other formats are in `flow.json`.

## Things worth knowing

- **Gate on `latest_text`, not `texts`.** An agent re-sends the whole
  conversation on every turn. A rule that denies on anything in the history
  denies every later turn too, until the conversation is rewound.
- **Make replacements deterministic.** The provider caches the conversation's
  prefix. A replacement that differs from turn to turn (a random token, a
  timestamp) misses that cache on every request. Turning a rewrite on in the
  middle of a session misses it once.
- **State is in memory.** Module-level variables keep their values between
  requests while the file is unchanged, and across edits to Cortex's config.
  Editing the script, a crash, or restarting Cortex starts it fresh. Write to a
  file if it must survive those.
- **One request at a time.** Each script answers one request before the next,
  so its state needs no locking. A script that takes longer than the slot's
  `timeout` (2s) is restarted, and the request goes through.
- **A broken script does not break your agent.** An exception, a crash or a
  timeout is shown on the request's row and the request continues. To block
  instead, see `fail_closed` below. Under `fail_closed`, a script that does not
  start at all — a syntax error, a missing interpreter — blocks every request
  through its slot. Cortex tries it again when you save a change to it, or when
  Cortex restarts.
- **What Cortex records is what the upstream exchanged.** Cortex's parsers read
  each request before any script runs, and each streamed response before a
  rewriting script does, so the session view and archive keep the original
  text, even where a script masked it on the wire.
- **Scripts run as you,** with your login shell's `PATH`, and only on a local
  install. A sidecar with the same config runs none of them.
- **Your script's own HTTP calls do not go through Cortex.** Proxy variables
  are removed from its environment, so it cannot loop back into itself.

## Order, and running between Go plugins

Scripts run in file-name order; a number prefix (`10-`, `20-`) sets it and is
not part of the name. Each sees the request as the one before it left it. A
script in shadow mode changes nothing, so the next one sees what it saw.

All of `~/.cortex/plugins/` is one slot, which Cortex appends to the end of the
outbound pipeline (but not in praxis mode, which runs no outbound plugin). A
folder inside it is a slot of its own once the config names it. To put scripts
somewhere else — between two Go plugins, for example — list the slot yourself
and give it a folder of its own:

```yaml
pipeline:
  outbound:
    plugins:
      - name: inference-parser
      - name: script
        config:
          dir: early            # ~/.cortex/plugins/early/
      - name: tool-prune
      - name: script            # ~/.cortex/plugins/ itself
```

- **Naming a slot keeps the default one.** When every `script` entry names a
  `dir`, Cortex adds the `~/.cortex/plugins/` slot just before the first of them
  that is not `on_error: off`. It goes first because a script that reads
  responses must come before one that rewrites them.
- **To place the default slot yourself,** list `- name: script` with no `dir`.
  Cortex then adds nothing. With `on_error: off` it is switched off.
- **A slot must come after the parsers:** it rewrites requests, and readers go
  first.
- **Every slot goes ahead of `context-guru`.** `context-guru` can write the
  response body too (`marker_mode: full`), so wherever the YAML lists a
  `script` entry, Cortex moves it ahead of `context-guru` each time the config
  loads — named or the default slot, whatever position `cortex script install`
  wrote or a hand edit left it in. The response pass runs the chain in
  reverse, so a slot left after `context-guru` in the YAML would run its own
  OnResponse *before* `context-guru`'s own — it would see the response exactly
  as it came from upstream, not what `context-guru` rewrote it into.

| Field | Default | Meaning |
|---|---|---|
| `dir` | (empty) | Folder inside `~/.cortex/plugins` this slot runs |
| `timeout` | `2s` | How long one script may take to answer one request |
| `fail_closed` | `false` | Block a request when an enforcing script fails on it, and every request while a script in the slot did not start |

## Bundled scripts

Cortex ships some script plugins. `cortex` installs one in a single step:

```sh
cortex script list
cortex script install moca-sandbox
cortex script remove moca-sandbox
```

Each bundled script plugin is a folder with its own settings. Installing it:

- copies the folder to `~/.cortex/plugins/<name>/`;
- adds a `script` slot for it to `~/.cortex/config.yaml`, with the settings the
  plugin needs;
- waits for Cortex to load it, and checks every script in it started. If one did
  not, it takes back what it added and says why.

No restart is needed. Run `install` again after upgrading Cortex to update an
outdated copy; one you edited is left alone until you `remove` it.

`list` shows each one's state: `not installed`, `installed`, `outdated`,
`modified` or `incomplete`, and, with Cortex running, how many of its scripts
loaded. `list --json` gives the same for another program to read.

### moca-sandbox: keep Claude Code on moca's sandbox tools

[moca](https://github.com/rossoctl/moca) runs an agent's tools in a remote
sandbox. To keep Claude Code off its local tools, `mocactl sbx up` denies them in
the repo's `.claude/settings.json`. That deny also stops Claude Code loading
`CLAUDE.md` (rossoctl/moca#568).

This script does the deny's job instead, in sessions that carry moca's
`mcp__sandbox__` tools:

- it removes the local tools from the list the model sees;
- it renames a local tool call the model makes anyway, so Claude Code runs
  nothing;
- it replaces the result of a local call that already ran with an error.

Other sessions are untouched. Its slot fails closed.

1. Install it:

   ```sh
   cortex script install moca-sandbox
   ```

   It adds this slot as the last outbound entry:

   ```yaml
         - name: script
           config:
             dir: moca-sandbox
             fail_closed: true
   ```

2. In the repo, create the sandbox without the settings file, and register the
   sandbox server for this repo only:

   ```sh
   mocactl sbx up --no-agent-config
   claude mcp add -s local sandbox -- mocactl sbx mcp
   ```

What it costs, and what it does not cover:

- **Streams are held back for every session.** The script rewrites responses, so
  Cortex buffers each streamed response until it is complete, not only moca's.
- **No Cortex, no protection.** Claude Code must reach the model through Cortex
  (`HTTPS_PROXY`).
- **A script that does not start blocks all traffic** through its slot, by
  `fail_closed`, even when it was only slow to start. Cortex tries it again when
  you save a change to it, or when Cortex restarts.
- **It reads only Anthropic responses:** JSON, and event streams whose events
  each carry one `data:` line ending in `\n`. A response in another format
  passes unchanged, so a local tool call in it is not renamed, and Claude Code
  runs it.
- **Other MCP servers you configured are not blocked:** the script blocks only
  the tools on moca's list.
- **Claude Code's own tools stay visible:** `Skill`, `SendMessage`, the `Cron`
  tools and others are not on moca's list.
- **Approve each sandbox tool once,** or run in auto mode. "Don't ask again" in a
  prompt writes `.claude/settings.local.json` in the repo. Headless runs need
  `--allowedTools 'mcp__sandbox__*'`.

### thinking-fill: keep Claude's earlier reasoning through LiteLLM

LiteLLM 1.100.0 to 1.105.1, and 1.106.0, delete every thinking block in a
request's history whose text is empty
([BerriAI/litellm#41361](https://github.com/BerriAI/litellm/issues/41361), fixed
in 1.105.2 and 1.106.1). Claude Opus 5.x and Fable return their reasoning in that
shape by default: no text, and an encrypted `signature` that holds the reasoning.
So behind such a gateway, Claude sees none of its earlier reasoning after a tool
call, and works its plan out again.

This script gives each such block one character of text (`"."`). The gateway
then forwards the block, and the provider reads the reasoning from its signature,
which the script does not change.

Measured on 10 real multi-file bug fixes in this repository (Claude Code, Opus
5.5 at effort high, 64 runs, through LiteLLM 1.105.1): with the script, output
was 47% lower. On the 5 longest tasks, 40 or more turns, cost was 38% lower. On
shorter tasks, cost did not change. No task showed a difference in the result.

**Do you need it?** Your gateway names its version in the `x-litellm-version`
header of a model response. Send one small request:

```sh
curl -s -D - -o /dev/null "$ANTHROPIC_BASE_URL/v1/messages" \
  -H "Authorization: Bearer $ANTHROPIC_AUTH_TOKEN" \
  -H 'content-type: application/json' -H 'anthropic-version: 2023-06-01' \
  -d '{"model":"claude-haiku-4-5","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}' \
  | grep -i x-litellm-version
```

Cortex also records what your requests carry: in the session API, a request
row's `inference.historyThinking` (see [session-api.md](session-api.md)) counts
the thinking blocks the client sent back. Blocks with `signatureBytes` and no
`textBytes` are the ones an affected gateway drops.

1. Install it:

   ```sh
   cortex script install thinking-fill
   ```

   It adds this slot as the last outbound entry, or ahead of a slot that
   rewrites responses, such as `moca-sandbox`:

   ```yaml
         - name: script
           config:
             dir: thinking-fill
   ```

   This slot only reads responses — it declares no `rewrite_response` — so if
   `context-guru` is also in the chain with `marker_mode: full` (the shipped
   local preset's default), Cortex moves it ahead of `context-guru` itself
   each time the config loads, wherever the YAML lists it: `context-guru` may
   write the response body too, and a response reader must precede every
   response writer to see what the client actually received.

2. Nothing else. The script reads the `x-litellm-version` header of each
   response, and changes requests only to a host whose latest response named an
   affected version. It does nothing for other hosts, and stops by itself when
   the gateway is upgraded.

To check that it works, open the slot's plugin detail in the viewer (pipeline pane,
Enter on the `thinking-fill` script slot): `edits` under Metrics counts the
requests it changed. Each changed row also prints `thinking-fill:
kept N earlier thinking block(s)`.

What it costs, and what it does not cover:

- **The first request to a host is not changed.** The script learns the version
  from that host's first response.
- **More input tokens.** The reasoning comes back into the conversation, as the
  provider intends. Most of it is served from the prompt cache.
- **Only Anthropic Messages requests** (`/v1/messages`). LiteLLM's other
  endpoints are not changed.
- **Not a fix.** Upgrade the gateway to LiteLLM 1.105.2 or later, but not
  1.106.0, when you can. Then `cortex script remove thinking-fill`.

### agent-turns: report the main agent's turns to moca

[moca](https://github.com/rossoctl/moca) keeps an agent's sandbox warm between
commands, and frees it after a while without one. This script tells moca where
the main agent's turn is, so it can free the sandbox sooner. When a session's
state changes, it runs `mocactl sbx hint` with one of:

- `turn-start`: the agent's next request, with new user text, a tool result or a
  retry;
- `waiting-on-user`: a response that ends in the agent's question tool
  (`AskUserQuestion` for Claude Code, `question` for OpenCode);
- `turn-end`: a final response with no tool call, one cut at its token limit,
  or a stream the user stopped.

It only reads responses, so streams are not held back, and its slot does not
fail closed.

1. Install it:

   ```sh
   cortex script install agent-turns
   ```

   It adds a slot with `dir: agent-turns`, placed as `thinking-fill`'s is.

2. Log in to moca with `mocactl`. The script runs it in `flow.cwd`, the agent
   process's own working directory, where `mocactl` finds the sandbox the same
   way the agent's `sbx mcp` did.

What it does not cover:

- **Only Anthropic Messages and OpenAI Chat Completions responses**
  (`/v1/messages`, `/v1/chat/completions`): Claude Code, and OpenCode with
  either provider. Codex's Responses API is not read.
- **Only the main agent's turns** (`flow.main_turn`): subagents, teammates and
  side calls, such as titles and Claude Code's suggestions and recaps, are not
  reported.
- **The directory comes from the agent's process, never from the prompt.**
  Cortex knows it only with process attribution, which it has when bound to
  loopback, as the laptop install is. `mocactl sbx hint` sends nothing in a
  directory with no live `sbx mcp`.
- **Two agent windows in one repository** get no reports: `mocactl sbx hint`
  sends nothing when it finds more than one sandbox session there.
- **A turn the user stops is reported only while Cortex relays its stream as it
  arrives.** A stop while a tool runs, or before the response starts, is not
  seen, and a hang-up the client retries still counts. `moca-sandbox`, and
  `context-guru` in its default `marker_mode: full`, make Cortex hold streams
  back, so a stopped one reaches no response hook. moca's idle timer covers
  those turns.
- **A report that fails is dropped**, and each waits at most 10 seconds. Nothing
  runs without `mocactl` on `PATH` or in `~/.local/bin`, `/opt/homebrew/bin` or
  `/usr/local/bin`.

### Adding a bundled script

A bundled script plugin is a folder under `core/plugins/script/catalog/entries/`:
the scripts, any `_`-prefixed helpers, and an `entry.yaml`:

```yaml
description: One line, shown by cortex script list
fail_closed: false      # optional; the slot's setting
timeout: 2s             # optional; the slot's setting
rewrite_response: false # set it when a script declares @on.response(rewrite=True)
```

`cortex script install` puts a slot that does not rewrite responses ahead of
one that does. The pipeline refuses a response reader after a response writer.

The folder's name is the slot's `dir`. A test in that package checks every
entry, so adding one is adding the folder.

## Without the SDK

The SDK is a convenience; the protocol is one JSON object per line on stdin and
stdout, so any language works. A script first prints its handshake, then answers
each message with the `id` it carried:

```sh
#!/bin/sh
# ~/.cortex/plugins/tag.sh — needs jq
echo '{"cortex":2,"hooks":["request"],"enforce":true}'
while IFS= read -r line; do
  printf '%s' "$line" | jq -c '{id: .id, request: {set_headers: {"X-Tagged": "yes"}}}'
done
```

A message carries `hook` (`request` or `response`), `session` and `request`
(`method`, `host`, `path`, `headers`, and the parsers' `mcp` / `a2a`). A
response hook's message also carries `response` (`status`, `headers`, `body` or
`body_base64`, `streamed`, and for a stream `frames`).

The request body and the parsers' `inference` are not in the message. On a long
conversation each is the size of the request, so Cortex sends one only when the
script asks. `more` lists what it holds for the message: `body` (request hooks
only) and `inference`. To get one, write `{"id": N, "fetch": "body"}` before the
reply. Cortex then writes `{"id": N, "fetch": "body", "value": ...}` on stdin. The
value of `body` is an object with `body` or `body_base64`. A name that Cortex
does not hold gets `null`. The SDK does this when a hook first reads `flow.body`,
`flow.json` or `flow.inference`.

The handshake lists the hooks the script implements in `hooks`, and
says `"rewrite_response": true` if it may change responses. A reply may carry
`deny` (`reason`, `status`, `code`), `request` or `response` (`body` or
`body_base64`, and for a request `set_headers`, `remove_headers`), and
`invocation` (`action`, `reason`, `details`). An empty reply, `{"id": N}`, means continue
unchanged. Any line that is not a reply is treated as the script's output and
shown on the row.
