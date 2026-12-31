# evolve (Self-Improvement Loop) Plugin

The `evolve` plugin connects Cortex to [altk-evolve](https://github.com/AgentToolkit/altk-evolve),
a service that learns *guidelines* — short instructions that would have steered an agent
better — from agent trajectories. It closes the loop [rossoctl#2653](https://github.com/rossoctl/rossoctl/issues/2653) describes:

1. **Capture** — the plugin records each completed main-agent turn as OpenAI chat messages.
2. **Learn** — when a session goes quiet, it sends the new turns to evolve, which distils
   guidelines from them into a **candidates** namespace.
3. **Inject** — on each main-agent request, it appends the guidelines relevant to the
   session's task, from a **reviewed** namespace (separate by default), to the system
   instructions.

Evolve is Python, so it runs beside Cortex and the plugin is a client of its stock MCP server
(`evolve-mcp --transport sse`). The tools it calls:

| Purpose | Tool |
|---|---|
| Fetch the task-relevant guidelines, with their text and provenance | `get_guidelines_with_attribution`, with `include_details` |
| Read their text and provenance, on an evolve without `include_details` | `list_entities` |
| Create the plugin's processing profile, once | `ensure_processing_profile` |
| Learn from a batch of turns | `process_trajectory` |

`include_details` ([altk-evolve #485](https://github.com/AgentToolkit/altk-evolve/pull/485)) returns each selected guideline's content and sources with
its id, in one call. An evolve that predates it rejects the argument; the plugin then asks
again without it and reads the guidelines with `list_entities`, a page at a time until it has
found the ones selected. It asks with `include_details` again after reconnecting, in case evolve
was upgraded.

## By default, nothing learned is injected until a person accepts it

Session content includes tool output: fetched web pages, file contents, command output. A
guideline distilled from it can carry text an attacker wrote, and injecting it makes that text
persistent across every later session. So learned guidelines land in `learn_namespace`
(default `cortex-candidates`), which the plugin never injects from, and are served only once
someone copies them into `serve_namespace` (default `cortex`):

```bash
evolve entities list cortex-candidates --type guideline     # review what was learned
evolve entities show cortex-candidates <id>                 # content and provenance
evolve entities add cortex --no-conflict-resolution \
  -c "<content>" -m '{"source_task_id": "...", "task_description": "..."}'   # accept
evolve entities delete cortex-candidates <id>               # clear the candidate
evolve entities delete cortex <id>                          # withdraw a served guideline
```

Keeping the sets in separate namespaces also keeps untrusted input away from what is served:
evolve's conflict resolution reconciles new guidelines only against the namespace they are
written to, so a trajectory can never rewrite or delete a reviewed guideline.

A withdrawn guideline stops being injected once each session's cache expires
(`cache_ttl_seconds`, default 30 minutes) and its guidelines are fetched again. If evolve
can't be reached then, the session keeps the guidelines it had, withdrawn ones included, and
its event says `refresh_failed`, until a refresh succeeds. To stop every guideline at once,
[turn evolve off](#turning-it-off).

### Serving what is learned, without review

Setting `learn_namespace` to the same namespace as `serve_namespace` turns the review off:
whatever evolve learns from a session is served to the next one. Use it only where every
session's input is trusted, such as a local demo. In that setup:

- An attacker's text in a tool result can become a guideline that later sessions are given.
- A guideline can reinforce itself: sessions given it tend to follow it, evolve can learn it
  again from that, and conflict resolution merges the copies, raising its support. At enough
  support it joins evolve's always-on core and is injected whatever the task.
- Withdrawing a guideline means deleting it from that namespace.

## What a request looks like

By default the block is appended after the existing system instructions — a trailing `system`
text block on Anthropic Messages, the last of the leading system and developer messages on Chat Completions,
`instructions` on the Responses API. With `placement: user` it instead leads the session's
first user message, wrapped in `<system-reminder>`, where Claude Code carries its own
harness context. Models attend to that position more than to the end of a long system
prompt, and some gateways drop trailing system blocks. The first user message is the same
on every turn, so either placement keeps the prompt cache hitting after the first request:

```text
<evolve-guidelines source="altk-evolve" ids="3,2">
Guidelines learned from earlier sessions on this machine. Apply them when they are relevant to the task; ignore them otherwise.
1. Verify the outputs of commands executed and cross-check them with the task requirements.
2. …
</evolve-guidelines>
```

Guidelines are fetched **once per session** (from the session's first user message, with the
agent's harness context removed) and the rendered block is cached, so every turn appends
identical bytes and the provider's prompt cache keeps hitting. Every `cache_ttl_seconds` the
plugin checks the guidelines again, and keeps the session's block while every guideline in it is
still served unchanged; guidelines accepted since then reach new sessions. The block changes,
and the provider re-reads the prompt after it once, when a served guideline is withdrawn, edited
or no longer selected, or when a session whose first fetch failed gets guidelines later. Requests the plugin leaves
alone: subagents, tool-less side calls (titles, summaries), sessions without an id, agents
outside `agents`, and its own calls (`X-Evolve-Cortex`).

## What is learned from

Only the main conversation of sessions the plugin saw: each main-agent exchange whose response
finished contributes the new user messages, the assistant's reply and tool calls, and the tool
results the next request carried (truncated to 4 KB each, errors marked `[error]`; the reply to
8 KB and each call's arguments to 4 KB). An exchange counts when it got a 2xx, or when the client
closed the stream after reading the end of it, as Codex does on every turn.
Harness context and `<evolve-guidelines>` blocks are stripped, so evolve does not learn from
the agent's own context or from its injected guidelines. Harness context is Claude Code's
`<system-reminder>` blocks, and the blocks Codex sends as user text ahead of the prompt: the
repo's AGENTS.md instructions, `<environment_context>` (cwd, shell, date) and the like,
removed from Codex's messages only. A session is sent once it has been idle for
`idle_after_seconds` with at least `min_turns` new turns; a resumed session sends only its new
turns, with the original task as context. So does a session the plugin first sees part-way
through (after a restart, a reload, or once evicted by `max_sessions`): it starts at the latest
prompt.

Each send is an identified batch (`source: cortex`, the session id, and a sequence number
unique to the plugin instance): a send that is retried after a timeout is skipped by evolve if
it was already processed. Unsent turns live in memory. A Cortex restart drops them, and so does
a config reload, which replaces the plugin instance: a change to any plugin's config does that,
the viewer's plugin toggles included. A learning call in progress is cancelled too, and evolve's
work on it is lost. The new instance doesn't send the earlier turns again; it learns from each
session's next prompt on.

### Which prompt evolve learns with

The plugin's processing profile names evolve's `environment-grounded` guideline prompt
(altk-evolve [#479](https://github.com/AgentToolkit/altk-evolve/pull/479)). Coding agents work
where the project states its own rules: a pre-commit hook, a CI check or an error message says
what to do. That prompt turns each such requirement into a step to take first ("before
committing, add an entry under `## Unreleased` in `CHANGES.md`"), where evolve's general
prompt tends to learn it as advice about recovering from the error. Set `guidelines_prompt` to
name another prompt, or to `""` to use whatever the evolve server is configured with
(`EVOLVE_GUIDELINES_PROMPT`).

An evolve that can't take the prompt still learns. If it predates [altk-evolve #479](https://github.com/AgentToolkit/altk-evolve/pull/479) it rejects the key, and
if it doesn't have the prompt it rejects the name. In both cases the plugin logs
`evolve can't take the configured guideline prompt` once, and creates the profile with the
server's default prompt. It asks with the prompt again after reconnecting.

## Seeing what it did

Evolve logs nothing when the config reloads: `reloader: pipelines swapped`, or
`reloader: reload failed`, is the only sign the entry was taken. The first main-agent request
in a session, from an agent in `agents`, with tools and task text, shows whether evolve answers
(evolve skips other requests): if it cannot, the log warns `evolve: guideline fetch failed` and
the request's `plugins.evolve` event has `"error": "evolve_unavailable"`.

`cortex doctor` lists the outbound plugins in `~/.cortex/config.yaml` and, for an `evolve`
entry that is on, says whether its server answers, or why Cortex refuses its settings.

Every handled request records an invocation (`modify` when the block was added, `skip` with a
reason otherwise) and publishes `plugins.evolve` on its session event:

```json
{"injected": true, "ids": ["3", "2"], "revisions": [null, null],
 "sources": ["cortex:<session>:<batch>", ""], "cached": true, "fetchedAt": "…"}
```

`ids` name exactly which guidelines shaped the request; `sources` is the session batch each
was learned from (comma-separated for a guideline consolidated from several). The viewer's detail pane shows the event; the plugin pane shows counters
(`requests injected`, `fetch errors`, `sessions sent to learn`, …).

## Failure policy: open

Evolve unreachable, slow (`timeout_ms`, default 3 s, paid once per session), or returning an
error means the request is forwarded **unchanged**, a fetch error is counted, and the plugin
tries again after `retry_after_seconds`. A session that already has guidelines keeps them
through a failed refresh. A failed learning send is sent again as it was, under its own batch
id, after a wait that doubles from 30 seconds; new turns wait for it and go in a later batch.
After 6 failed sends the batch is dropped, with a warning and a `batches dropped` count.

## Configuration

The default release builds include the plugin; the `hostegress` build does not. To turn it on,
start [evolve's server](#running-evolve-beside-cortex), then run:

```bash
cortex pipeline enable evolve
```

Or press `O` on `evolve` in the Pipeline pane of `cortex observe`. Either adds an `evolve`
entry to the end of `pipeline.outbound.plugins` in `~/.cortex/config.yaml`, after
`context-guru`, which could otherwise compact the guidelines away. Cortex loads it without a
restart, and `cortex setup` and updates keep the entry. To change a setting below, add it to
the entry:

```yaml
      - name: evolve
        config:
          agents: [claude-code]
```

| Field | Default | Meaning |
|---|---|---|
| `endpoint` | `http://127.0.0.1:8201/sse` | SSE URL of `evolve-mcp --transport sse`. Learning sends session turns to it, so it must be your own evolve server. |
| `serve_namespace` | `cortex` | Guidelines injected from: the reviewed set, unless it is also `learn_namespace`. |
| `learn_namespace` | `cortex-candidates` | Learned guidelines, for review. Set it to `serve_namespace` to serve them [without review](#serving-what-is-learned-without-review). |
| `processing_profile` | `cortex` | Evolve profile created and used for learning. |
| `guidelines_prompt` | `environment-grounded` | Evolve guideline prompt the profile learns with. `""`: the evolve server's own default. See [Which prompt evolve learns with](#which-prompt-evolve-learns-with). |
| `inject` | `true` | Append guidelines to main-agent requests. |
| `placement` | `system` | `system`: after the system instructions. `user`: a `<system-reminder>` leading the first user message. |
| `learn` | `true` | Send idle sessions' new turns to evolve. |
| `agents` | all | Client names to act on (`claude-code`, `codex`, `bob`, `opencode`). |
| `top_k` | `8` | Most guidelines injected per session. |
| `timeout_ms` | `3000` | Timeout for fetching a session's guidelines. |
| `learn_timeout_seconds` | `300` | Timeout for one learning call (evolve runs an LLM). |
| `cache_ttl_seconds` | `1800` | How long a session's guidelines are reused. |
| `retry_after_seconds` | `60` | Back-off after a failed fetch. |
| `idle_after_seconds` | `900` | Quiet time before a session's new turns are sent. |
| `min_turns` | `2` | Fewest new turns worth learning from. |
| `max_sessions` | `1024` | Sessions tracked for caching and learning. |

`on_error: observe` computes the block and publishes the event without changing any bytes.

## Running evolve beside Cortex

Evolve's MCP server is the `evolve-mcp` command of the
[`altk-evolve`](https://pypi.org/project/altk-evolve/) package.
[uv](https://docs.astral.sh/uv/) runs it without an install, fetching Python 3.12 or later if
it needs to. uv notes that the command comes from the `altk-evolve-core` dependency; keep
`--from altk-evolve` anyway, since it also installs what retrieval mode needs:

```bash
export EVOLVE_MODEL_NAME=<litellm model, such as litellm_proxy/Azure/gpt-4o> \
  LITELLM_PROXY_API_BASE=<your litellm gateway> LITELLM_PROXY_API_KEY=<key> \
  EVOLVE_INJECTION_MODE=retrieval \
  EVOLVE_BACKEND=filesystem EVOLVE_DATA_DIR="$HOME/.evolve/data" \
  EVOLVE_OTEL_ENABLED=false
env -u HTTPS_PROXY uvx --from altk-evolve evolve-mcp --transport sse --port 8201
```

- `EVOLVE_MODEL_NAME` is the model evolve generates guidelines with: any litellm model, with
  its provider's credentials (such as `OPENAI_API_KEY`) in place of `LITELLM_PROXY_*`.
- `EVOLVE_INJECTION_MODE=retrieval` is **required**: the default mode matches the task text
  literally and on the filesystem backend almost never returns anything.
- `EVOLVE_BACKEND` and `EVOLVE_DATA_DIR` keep the guidelines as files under that directory.
  Give it as an absolute path: evolve does not expand `~`. Run the [review
  commands](#by-default-nothing-learned-is-injected-until-a-person-accepts-it) in a shell with
  the same two set, as `uvx --from altk-evolve evolve entities …`.
- Unset `HTTPS_PROXY` so evolve's own LLM calls do not route through Cortex and get recorded
  as agent traffic.
- `EVOLVE_OTEL_ENABLED=false` stops evolve exporting telemetry to an absent collector.
- Start it from a directory with no `evolve.hooks.yaml` or `.env`, which evolve reads from the
  directory it starts in. It also reads `${XDG_CONFIG_HOME:-~/.config}/evolve/hooks.yaml` from
  any directory, so make sure that file does not exist.
- altk-evolve 1.10.0, the newest release, lacks `include_details` and the
  `environment-grounded` prompt. The plugin then reads guidelines with `list_entities`,
  silently, and learns with evolve's default prompt, warning once per connection. Claude models
  on Bedrock cannot generate guidelines with 1.10.0.
- **The MCP server has no authentication**: any local process can read and change the
  guidelines it serves. Bind it to loopback (the default) and run it only on a single-user
  machine. A shared or remote Cortex needs an authenticated evolve before it can use this.

[evolve-plugin-e2e.md](evolve-plugin-e2e.md) walks the whole loop on a separate development
build of Cortex, which you need only to work on the plugin.

## Turning it off

Run `cortex pipeline disable evolve`, or press `O` on it in the Pipeline pane. That sets
`on_error: off` on the entry and keeps its settings for `cortex pipeline enable evolve`.
Learned guidelines stay in evolve.

## Not yet

- **Shadow evaluation.** Adoption is a manual copy today. Injecting a candidate on a fraction
  of sessions and promoting it only when cost and an outcome signal strictly beat the baseline
  ([rossoctl#2653](https://github.com/rossoctl/rossoctl/issues/2653), SkillOpt's gate) is the next step.
- Redaction of session content before it reaches evolve's LLM (evolve's hooks can do this but
  are opt-in), and subagent trajectories.
- Ordering with `context-guru`, which may compact the block away; place `evolve` after it.
