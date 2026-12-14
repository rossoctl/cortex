---
title: See what your agents spent
sidebar_label: What your agents spent
sidebar_position: 4
description: "Spend by model, agent and project, usage over time, your week's cost, and history from before Cortex."
---

# See what your agents spent

## See where your tokens went

Knowing what you pay for tells you where you can save. `$` on Sessions opens the band into a breakdown:

- **WHERE IT WENT** splits the spend by rate tier: output, cache-read, cache-write and input. A cache write stores part of the prompt in the provider's cache, at a higher price. A cache read is a later turn's use of that part, at a much lower price. In this example, cache writes are almost half of the spend.
- **BY MODEL** shows the spend of each model, and `a` switches it to each endpoint or each agent.

`w` changes the period: the last hour, today, 7 days or this month. [Pricing][pricing]

![The spend breakdown, circled: spend by rate tier, and spend by model](../assets/walkthrough/spend.png)

## Open the agents view

If you use more than one coding agent, the **Agents** pane compares them: one row for each agent, with its sessions and what it spent. `A` opens it. `Enter` on an agent splits its spend by project, the git repository that it ran in, so you can see which project costs the most. `w` changes the period.

![The Agents pane: each coding agent, with its spend split by project](../assets/walkthrough/agents.png)

## See your usage charts

The **Usage** pane shows trends over time, such as a spike in tokens or in errors. `u` opens it for all your sessions, or, on Events, for that one session. Under the chart are the totals for the window: requests, errors, tokens and cost.

- `m` changes the metric: tokens, requests, errors, latency or cost.
- `w` changes the window: 10 minutes, 1 hour or 6 hours.
- `o` splits each bar, for example by status or by host.

![The Usage pane: one session's tokens over the last 6 hours](../assets/walkthrough/usage.png)

## Check your week's cost

You do not need the viewer to see what you spent. `cortex cost` prints the same figures in a shell, for a quick check or for a script:

```sh
cortex cost --window 7d
```

It shows what your agents spent in the last seven days, split by token type, and what Cortex saved. `--by agent`, `--by model` or `--by project` give one row for each label. [Guide][cost]

![The output of cortex cost --window 7d](../assets/walkthrough/cost.png)

## Import your old history

Cortex can also show the sessions from before you installed it, so that your totals are complete from the first day. It reads the transcripts that your agents keep on disk:

```sh
cortex import
```

In Sessions, an imported session has `(*)` before its title, and its cost counts in the band, in `$` and in Agents. [Guide][import]

To see what an import would add without changing anything, you can do a dry run with `--dry-run`, like the following. It prints, for each agent, how many sessions an import would add and how many it would skip.

![The output of cortex import --dry-run](../assets/walkthrough/import.png)


[cost]: ../../../cmd/agentop/README.md#what-your-agents-have-spent-cortex-cost
[import]: ../../../cmd/agentop/README.md#importing-agent-history-cortex-import
[pricing]: ../../pricing.md
