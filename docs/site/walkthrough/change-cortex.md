---
title: Change what Cortex does
sidebar_label: Change what Cortex does
sidebar_position: 5
description: "See and change the plugins Cortex runs, turn on tool pruning, and use another inference server."
---

# Change what Cortex does

## See Cortex's plugins

Plugins add features to Cortex. Every request passes through them in order, and each one can read the request or change it. Some cut your token use, such as `context-guru`. Some send each agent to the server that you choose, such as `inference-router`. Others make your agents' traffic safer, such as `opa`, which blocks the requests that a policy forbids, or set a daily spend cap, such as `litellm-budget-track`.

`P` on Sessions opens the **Pipeline** pane, which lists the plugins that run, in order. Under `── available ──` are the plugins that this Cortex has but does not run. `Enter` on a plugin shows what it does and how it is set up. [Plugin catalog][plugins]

![The Pipeline pane: the plugins that run, and the available ones below them](../assets/walkthrough/pipeline.png)

## Turn on tool pruning

Claude Code describes every tool it has to the model on every turn, often in tens of thousands of tokens, including the tools that you never use. Cortex can stop sending the ones that you have not called in the last 30 days, with one command:

```sh
cortex tools scan --write ~/.cortex/config.yaml
```

The command adds those tools to the list of `context-guru`'s `toolfilter`, which then removes them from each request. Each prompt gets 4% to 20% smaller, and Cortex loads the change without a restart. The saving shows in `context-guru`'s metrics in the Pipeline pane. This works for Claude Code only. [Guide][prune]

## Use another inference server

When a server is down or you run out of tokens on it, Cortex can send your agent's requests to a different server, with no change to your agent's settings. You add a server with `cortex server add`, for example an IBM LiteLLM gateway, IBM Bob's gateway, or Ollama on your laptop ([Pick a server][servers]).

`S` on a session in Sessions moves that one session. The picker shows how many tokens of the session's context the new server has to cache again. `S` on an agent in Agents sends all of that agent's new sessions to the server.

![The server picker over the Sessions pane, moving one session to litellm-internal](../assets/walkthrough/server-picker.png)


[plugins]: ../../plugin-catalog.md
[prune]: ../../laptop-token-savings.md#turn-it-on
[servers]: ../../inference-servers.md#pick-a-server
