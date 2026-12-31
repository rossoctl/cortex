# A walkthrough of Cortex

This walkthrough shows what everyday use of Cortex looks like. Cortex is a local proxy that sits between your coding agent and its model, and lets you see every model call, tool call and dollar that your agent spends. For each key and command in more detail, see [Using cortex](using-cortex.md).

## Install Cortex

On macOS or Linux:

```sh
curl -fsSL https://www.rossoctl.dev/cortex/install.sh | sh
```

On Windows (preview), run this in PowerShell. Then run `cortex serve --local` in a new terminal, and leave that terminal open. [Cortex on Windows](windows.md)

```powershell
irm https://www.rossoctl.dev/cortex/install.ps1 | iex
```

In a new terminal, connect your agent, then start or restart it:

```sh
cortex configure claude-code enable    # or bob, codex, opencode, pi
```

Cortex works with Claude Code, IBM Bob, Codex, OpenCode and Pi, and with [other agents](agents/any-agent.md) too. The older `agentop` spelling of each command still works: it runs `cortex`.

## The Sessions pane

The viewer opens with `cortex observe`, on the **Sessions** pane. If more than one agent has sessions, it opens on the **Agents** pane instead: `Enter` on **All projects**, under **All agents**, lists every session. Here you can see at a glance which sessions used the most tokens and cost the most. Each row is one session, and with more than one agent, `AGENT` says which one ran it. The band at the top shows what all your agents spent in the last hour, today, the last 7 days and this month.

![The Sessions pane: the spend band at the top, and one row for each session](assets/walkthrough/sessions.svg)

### Check how full your context got

`CTX(1M)` shows how full each conversation's context window was on its latest turn, as a bar against one million tokens. The fuller the context, the more tokens your agent sends on every turn, so the bar helps you decide when to start a fresh session. [How CTX works][ctx]

![The Sessions pane, with the CTX(1M) column circled](assets/walkthrough/sessions-ctx.svg)

### See what Cortex saved you

Cortex saves you money without any change to how you work. Its `context-guru` plugin runs by default and makes each request smaller before it reaches the model. `SAVED~` shows what that saved in each session, in US dollars. The `~` means that the figure is an estimate. It is a net figure: when a change makes the provider write its prompt cache again, that costs extra, so a session can show a negative saving. [What to expect][savings]

![The Sessions pane, with the SAVED~ column circled](assets/walkthrough/sessions-saved.svg)

### Open the key help

You do not need to remember any keys. `?` on any pane explains what the pane shows, lists its keys, and names the keys that open the other panes.

![The key help over the Sessions pane](assets/walkthrough/key-help.svg)

## Look inside a session

### Watch a live session

Cortex shows what your agent does while it works, one request at a time. `Enter` on a session opens its **Events** pane, where each request appears as a new row.

A model call names the model in `METHOD`, and `ACTION` and `PLUGIN` say what Cortex did to it, such as `context-guru` making it smaller. A tool call is a tool that your agent ran on your machine, such as a shell command, and is marked `┣⚒` or `┗⚒` in the `#` column. The other rows are the rest of its traffic, such as the requests to `github.com` here, and downloads and telemetry that you may not know it sends. When the terminal is too narrow for every column, the footer says how many are hidden.

![The Events pane: model calls, tool calls, requests to github.com, and the header of a subagent block](assets/walkthrough/events.svg)

### Find your prompt

The **Detail** pane lets you inspect every request that your agent sends and every response that it gets back, so you can even find your prompt. `Enter` on a model call opens it. The **request** comes first. Here, it is the session's first request, and its user message is your prompt.

![The Detail pane: the request, with the prompt circled](assets/walkthrough/detail-request.svg)

`Tab` jumps to the **response**.

![The Detail pane: the model's response, with its heading circled](assets/walkthrough/detail-response.svg)

### See the tool calls

Cortex shows every tool that your agent ran on your machine, in the order that it ran them. Tool calls are the rows marked `⚒`, and `METHOD` shows the tool's name. Here, `Agent` is the tool that starts a subagent.

![The Events pane, with the tool calls circled](assets/walkthrough/events-tools.svg)

### Find a background model call

Not every model call is one that you asked for. Agents also make calls on their own, such as the one that names the session, and those calls cost money too. Some of them go to a different model from the one that the main agent uses, so they show a different name in `METHOD`.

![The Events pane, with the calls to claude-opus-5-5 circled in green and the calls to claude-sonnet-5 circled in red](assets/walkthrough/background-call.svg)

### Open a subagent block

When your agent hands work to subagents, Cortex shows what each one did and what it cost, apart from the main agent. Events groups each subagent's calls under one header row with the subagent's task, its messages, tokens and cost. `Enter` on the header opens or closes the block.

![The Events pane: an open subagent block, with its header circled](assets/walkthrough/subagent-block.svg)

## See where the time went

### Open the timeline

When a session feels slow, the **Timeline** shows why: whether the time went to the model, to tools, to subagents or to waiting on you. `T` opens it from Sessions, Events or Detail. It has a row for the main agent, a row under it for each subagent, and a row for each host that the session sent requests to. The legend under the chart says what each color means. At the right of each agent row are its model time, its tool time and its output tokens per second.

`w` changes the window: the whole session, or its last 5 minutes, hour or 24 hours when the session is longer than that. `←` and `→` pick a moment, and the line under the chart lists the tools that ran then and how long each one took. `Enter` opens Events at that moment's first tool.

![The Timeline pane: the main agent, its five subagents, and the hosts that the session sent requests to](assets/walkthrough/timeline.svg)

### Sort by slowest call

You can sort the events by any column, which is a quick way to find the slowest or the most expensive calls. For example, to sort by duration, you open the column picker with `c`, move to `DURATION` and press `s`. The picker lists every column and what it shows, including the columns that do not fit on the screen, and it can also hide or show them.

![The column picker over the Events pane](assets/walkthrough/column-picker.svg)

The slowest calls then come first, and the footer shows `[sort: DURATION▼]`.

![The Events pane sorted by duration, with the sort circled in the footer](assets/walkthrough/sort-duration.svg)

## See what your agents spent

### See where your tokens went

Knowing what you pay for tells you where you can save. `$` on Sessions opens the band into a breakdown:

- **WHERE IT WENT** splits the spend by rate tier: output, cache-read, cache-write and input. A cache write stores part of the prompt in the provider's cache, at a higher price. A cache read is a later turn's use of that part, at a much lower price. In this example, cache reads are more than half of the spend.
- **BY MODEL** shows the spend of each model, and `a` switches it to each endpoint or each agent.

`w` changes the period: the last hour, today, 7 days or this month. [Pricing][pricing]

![The spend breakdown, circled: spend by rate tier, and spend by model](assets/walkthrough/spend.svg)

### Open the agents view

If you use more than one coding agent, the **Agents** pane compares them: one row for each agent, with its sessions and what it spent. `A` opens it. `Enter` on an agent splits its spend by project, the git repository that it ran in, so you can see which project costs the most. `w` changes the period.

![The Agents pane: claude-code, bob and codex, each with its spend split by project](assets/walkthrough/agents.svg)

### See your usage charts

The **Usage** pane shows trends over time, such as a spike in tokens or in errors. `u` opens it for all your sessions, or, on Events, for that one session. Under the chart are the totals for the window: requests, errors, tokens and cost.

- `m` changes the metric: tokens, requests, errors, latency or cost.
- `w` changes the window: 10 minutes, 1 hour or 6 hours.
- `o` splits each bar, for example by status or by host.

![The Usage pane: the tokens of all sessions over the last 10 minutes](assets/walkthrough/usage.svg)

### Check your week's cost

You do not need the viewer to see what you spent. `cortex cost` prints the same figures in a shell, for a quick check or for a script:

```sh
cortex cost --window 7d
```

It shows what your agents spent in the last seven days, split by token type, and what Cortex saved. `--by agent`, `--by model` or `--by project` give one row for each label. [Guide][cost]

![The output of cortex cost --window 7d](assets/walkthrough/cost.svg)

### Import your old history

Cortex can also show the sessions from before you installed it, so that your totals are complete from the first day. It reads the transcripts that your agents keep on disk:

```sh
cortex import
```

In Sessions, an imported session has `(*)` before its title, and its cost counts in the band, in `$` and in Agents. [Guide][import]

To see what an import would add without changing anything, you can do a dry run with `--dry-run`, like the following. It prints, for each agent, how many sessions an import would add and how many it would skip.

![The output of cortex import --dry-run](assets/walkthrough/import.svg)

## Change what Cortex does

### See Cortex's plugins

Plugins add features to Cortex. Every request passes through them in order, and each one can read the request or change it. Some cut your token use, such as `context-guru`. Some send each agent to the server that you choose, such as `inference-router`. Others make your agents' traffic safer, such as `opa`, which blocks the requests that a policy forbids, or set a daily spend cap, such as `litellm-budget-track`.

`P` on Sessions opens the **Pipeline** pane, which lists the plugins that run, in order. Under `── available ──` are the plugins that this Cortex has but does not run. `Enter` on a plugin shows what it does and how it is set up, and `O` turns it on or off. [Plugin catalog][plugins]

![The Pipeline pane: the six plugins that run, and the twelve available ones below them](assets/walkthrough/pipeline.svg)

### Turn on tool pruning

Claude Code describes every tool it has to the model on every turn, often in tens of thousands of tokens, including the tools that you never use. Cortex can stop sending the ones that you have not called in the last 30 days, with one command:

```sh
cortex tools scan --write ~/.cortex/config.yaml
```

The command adds those tools to the list of `context-guru`'s `toolfilter`, which then removes them from each request. Each prompt gets 4% to 20% smaller, and Cortex loads the change without a restart. The saving shows in `context-guru`'s metrics in the Pipeline pane. This works for Claude Code only. [Guide][prune]

### Use another inference server

When a server is down or you run out of tokens on it, Cortex can send your agent's requests to a different server, with no change to your agent's settings. You add a server with `cortex server add`, for example an IBM LiteLLM gateway, IBM Bob's gateway, or Ollama on your laptop ([Pick a server][servers]).

`S` on a session in Sessions moves that one session. The picker shows how many tokens of the session's context the new server has to cache again. `S` on an agent in Agents sends all of that agent's new sessions to the server.

![The server picker over the Sessions pane, moving one session to litellm](assets/walkthrough/server-picker.svg)

## Keep your data private

### Keep a session out of the recording

Cortex keeps a record of your sessions, and that record stays on your laptop: Cortex never uploads it anywhere. You can export it yourself, to a file on your laptop, with `cortex export`. If you want to keep a session out of the record, you can start Claude Code with `cortex exec --no-record -- claude`. A session started this way still shows live, but Cortex keeps none of it on disk, so it is not in an export either. Its title starts with `(not recorded)`. `R` on a session that is already running stops recording it and erases what was recorded. This works for Claude Code only. [Guide][no-record]

![The Sessions pane, with a session marked (not recorded) circled](assets/walkthrough/not-recorded.svg)

### Erase one session

You can also remove a session after the fact. `x` on a session, then `y`, deletes it from memory and from disk, and you cannot get it back. Your cost history stays. If an agent is still using the session, its next request brings the session back. [Guide][erase]

![The confirmation before Cortex erases a session](assets/walkthrough/erase.svg)

[ctx]: ../cmd/agentop/README.md#how-ctx-is-derived
[cost]: ../cmd/agentop/README.md#what-your-agents-have-spent-cortex-cost
[import]: ../cmd/agentop/README.md#importing-agent-history-cortex-import
[pricing]: pricing.md
[savings]: laptop-token-savings.md#what-to-expect
[prune]: laptop-token-savings.md#turn-it-on
[servers]: inference-servers.md#pick-a-server
[no-record]: session-api.md#keeping-a-session-out-of-the-archive
[erase]: using-cortex.md#erase-history
[plugins]: plugin-catalog.md
