---
title: Prerequisites
sidebar_position: 2
description: What you need before you install Cortex on your machine.
---

# Prerequisites

To run Cortex on your own machine, you need:

| You need | Details |
| --- | --- |
| **macOS or Linux** | On an Intel/AMD (amd64) or ARM (arm64) processor. Windows is in preview: see [Cortex on Windows](../windows.md). |
| **A terminal with `curl` and `tar`** | The installer uses them to download and unpack Cortex. Both come with macOS and with most Linux distributions. |
| **A supported AI agent** | [Claude Code](../agents/claude-code.md), [Codex](../agents/codex.md), [OpenCode](../agents/opencode.md), [IBM Bob](../agents/bob.md) or [Pi](../agents/pi.md). [Other agents](../agents/any-agent.md) work too, with one extra step. |
| **The agent's own model access** | An API key or subscription that the agent already uses. Cortex uses what the agent sends. It needs no account or key of its own. |

You don't need:

- **Administrator rights.** Cortex installs into your home directory (`~/.local/bin` and
  `~/.cortex`) and runs as a user service.
- **Kubernetes, a cloud account, or a sign-up.**
- **Any change to your agent's code.** Cortex changes only the agent's configuration, so that the
  agent sends its traffic through Cortex. For IBM Bob and Pi it also adds a shell function to
  `~/.zshrc` or `~/.bashrc`. One command undoes the change.

## Good to know

- **Cortex creates its own certificate authority (CA)** on your machine, in `~/.cortex/ca`. It
  uses the CA to read the agent's encrypted traffic, and tells the agents it wires to trust that
  CA. It does not add the CA to your system keychain.
- **Cortex listens on `127.0.0.1:47600`.** If another program already uses that port, the
  installer says so.
- **By default, Cortex sends its savings counters to a collector every minute.** The counters
  are tokens and dollars saved, and request counts and timings by model. They never include a
  prompt, path, host, session or key. [Your data](../your-data.md#what-leaves-your-machine) says
  how to turn this off.

## Next

[Get started](get-started.md): install Cortex and watch your first session.
