---
title: Cortex
sidebar_label: Overview
sidebar_position: 1
slug: /
description: Cortex sits between an AI agent and the services it calls, so you can see, and control, every model call and tool call the agent makes.
---

# Cortex

**See and control every call your AI agents make.**

Cortex is a small program that sits between an AI agent and the services the agent calls:
the model it talks to, and the tools and APIs it uses. The agent's requests pass through Cortex
on their way out. Cortex reads them, so it can show you what the agent did and what it cost,
make the request cheaper, and stop requests the agent should not make. The agent itself does
not change. (A few programs an agent runs keep their encrypted traffic unread unless you trust
Cortex's certificate authority: [which ones, and why](../ca-trust.md).)

![Your agent sends every request through Cortex, which intercepts it, understands the model calls, tool calls and cost, acts with plugins for savings and policy, and records it, before the request goes on to the models or tools.](assets/cortex-pipeline-light.svg#gh-light-mode-only)
![Your agent sends every request through Cortex, which intercepts it, understands the model calls, tool calls and cost, acts with plugins for savings and policy, and records it, before the request goes on to the models or tools.](assets/cortex-pipeline-dark.svg#gh-dark-mode-only)

## Why it matters

Agents are a black box. A coding agent can run for an hour, make hundreds of model calls,
start subagents and run shell commands, and all you see is the final answer and the bill.
Cortex opens the box:

- **Visibility.** Every session, model call, tool call and subagent, live, with how long
  each took. See why a turn was slow, or that the agent has been waiting on a question for
  you in a tab you weren't watching.
- **Cost.** Tokens and dollars per session, per project and per agent. By default, Cortex
  makes each request's context smaller before it reaches the model, so the same work costs
  less. It can also leave out the tool definitions the agent never calls.
- **Control.** Opt-in plugins check each request against a policy, block tool calls that
  don't match what the user asked for, and cap what agents spend.
- **No lock-in.** Cortex works with the agents and model providers you already use. To
  turn it off, you unwire one agent or stop the service.

## Where it runs

| Where | What it looks like |
| --- | --- |
| **Your laptop** | One binary on macOS or Linux, with Windows in preview. It runs as a background service. The `cortex observe` viewer runs in your terminal. |
| **A remote machine** | The same program on a VM or server. You watch it from your laptop over an encrypted tunnel. |
| **Kubernetes** | A sidecar next to each agent workload. It gives each workload an identity and the right credentials for each call, and adds guardrails, egress control and spend caps. |

This section covers the laptop, which is where most people start. For a remote machine or
Kubernetes, see [the full reference](../README.md).

## Status

Cortex is open source under Apache-2.0. Your sessions and their content stay on your
machine: Cortex listens only on `127.0.0.1`, and it keeps its history in `~/.cortex`.
[Your data](../your-data.md) says what Cortex records, what it sends, and how to turn that
off.

## Next

- [Prerequisites](prerequisites.md): what you need before you install.
- [Get started](get-started.md): install Cortex and watch your first session, in about
  five minutes.
- [A walkthrough of Cortex](../walkthrough.md): a tour of the viewer, with screenshots from real sessions.
