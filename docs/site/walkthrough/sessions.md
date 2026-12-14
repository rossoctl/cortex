---
title: The Sessions pane
sidebar_label: Sessions
sidebar_position: 1
description: "The Sessions pane: what each session used and cost, how full its context got, and what Cortex saved."
---

# The Sessions pane

The viewer opens with `cortex observe`, on the **Sessions** pane. Here you can see at a glance which sessions used the most tokens and cost the most. Each row is one session of your agent. The band at the top shows what all your agents spent in the last hour, today, the last 7 days and this month.

![The Sessions pane: the spend band at the top, and one row for each session](../assets/walkthrough/sessions.png)

## Check how full your context got

`CTX(1M)` shows how full each conversation's context window was on its latest turn, as a bar against one million tokens. The fuller the context, the more tokens your agent sends on every turn, so the bar helps you decide when to start a fresh session. [How CTX works][ctx]

![The Sessions pane, with the CTX(1M) column circled](../assets/walkthrough/sessions-ctx.png)

## See what Cortex saved you

Cortex saves you money without any change to how you work. Its `context-guru` plugin runs by default and makes each request smaller before it reaches the model. `SAVED~` shows what that saved in each session, in US dollars. The `~` means that the figure is an estimate. It is a net figure: when a change makes the provider write its prompt cache again, that costs extra, so a session can show a negative saving. [What to expect][savings]

![The Sessions pane, with the SAVED~ column circled](../assets/walkthrough/sessions-saved.png)

## Open the key help

You do not need to remember any keys. `?` on any pane explains what the pane shows, lists its keys, and names the keys that open the other panes.

![The key help over the Sessions pane](../assets/walkthrough/key-help.png)


[ctx]: ../../../cmd/agentop/README.md#how-ctx-is-derived
[savings]: ../../laptop-token-savings.md#what-to-expect
