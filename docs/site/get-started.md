---
title: Get started
sidebar_position: 3
description: Install Cortex, route your agent through it, and watch your first session live, in about five minutes.
---

# Get started

In about five minutes, you install Cortex, send your coding agent's traffic through it, and
watch a session live. This page uses Claude Code. For another agent, change the name in
step 2.

Before you start, check the [prerequisites](prerequisites.md).

## 1. Install Cortex

On macOS or Linux:

```sh
curl -fsSL https://www.rossoctl.dev/cortex/install.sh | sh
```

The installer lists what it will change and asks once before it changes anything. It installs
the `cortex` command to `~/.local/bin`, writes its settings to `~/.cortex`, and starts Cortex
as a background service.

On Windows (preview), run `irm https://www.rossoctl.dev/cortex/install.ps1 | iex` in
PowerShell, then follow [Cortex on Windows](../windows.md).

## 2. Connect your agent

Open a **new** terminal, so that it finds the `cortex` command, and run:

```sh
cortex configure claude-code enable
```

For another agent, use `codex`, `opencode`, `bob` or `pi` in place of `claude-code`. This
step changes only the agent's settings, so that its requests go through Cortex.

## 3. Use your agent as usual

Start your agent, or restart it if it is already running. An agent reads its settings only
when it starts.

```sh
claude
```

Give it some work, as you normally would.

## 4. Watch it live

In another terminal, open the viewer:

```sh
cortex observe
```

The viewer shows one row for each session, with the tokens it used and what it cost. Press
`Enter` on a session to see each model call and tool call as it happens. Press `?` on any
screen for its keys.

To check that everything is set up, run `cortex doctor`. It changes nothing, and it ends each
problem it finds with the command that fixes it.

## Turn it off

| To… | Run |
| --- | --- |
| Stop routing one agent through Cortex | `cortex configure claude-code disable`, then restart the agent |
| Stop routing every agent | `cortex configure all disable`, then restart the agents |
| Remove Cortex and its data | `cortex uninstall --purge` |

## Next

- [Walkthrough](walkthrough/index.md): what each screen of the viewer shows, with screenshots.
- [Using cortex](../using-cortex.md): every task, key and command.
- [Troubleshooting](../troubleshooting.md): what to do when something doesn't work.
