---
title: Look inside a session
sidebar_label: Inside a session
sidebar_position: 2
description: "Watch a live session, find your prompt, and see every tool call, background model call and subagent."
---

# Look inside a session

## Watch a live session

Cortex shows what your agent does while it works, one request at a time. `Enter` on a session opens its **Events** pane, where each request appears as a new row.

A model call names the model in `METHOD`. A tool call is a tool that your agent ran on your machine, such as a shell command, and is marked `┣⚒` or `┗⚒` in the `#` column. The other rows are traffic that you may not know your agent sends, such as downloads and telemetry. When the terminal is too narrow for every column, the footer says how many are hidden.

![The Events pane: model calls, tool calls, two subagent blocks and the agent's other traffic](../assets/walkthrough/events.png)

## Find your prompt

The **Detail** pane lets you inspect every request that your agent sends and every response that it gets back, so you can even find your prompt. `Enter` on a model call opens it. The **request** comes first. Here, it is Claude Code asking a model for a title for the session, with your prompt inside it.

![The Detail pane: the request, with the prompt circled](../assets/walkthrough/detail-request.png)

`Tab` jumps to the **response**.

![The Detail pane: the model's response](../assets/walkthrough/detail-response.png)

## See the tool calls

Cortex shows every tool that your agent ran on your machine, in the order that it ran them. Tool calls are the rows marked `⚒`, and `METHOD` shows the tool's name. Here, `Agent` is the tool that starts a subagent.

![The Events pane, with the tool calls circled](../assets/walkthrough/events-tools.png)

## Find a background model call

Not every model call is one that you asked for. Agents also make calls on their own, such as the title call above, and those calls cost money too. Some of them go to a different model from the one that the main agent uses, so they show a different name in `METHOD`.

![The Events pane: calls to claude-opus-5-5 circled in green, and calls to claude-sonnet-5 circled in red](../assets/walkthrough/background-call.png)

## Open a subagent block

When your agent hands work to subagents, Cortex shows what each one did and what it cost, apart from the main agent. Events groups each subagent's calls under one header row with the subagent's task, its messages, tokens and cost. `Enter` on the header opens or closes the block.

![The Events pane: two open subagent blocks, with their headers circled](../assets/walkthrough/subagent-block.png)

