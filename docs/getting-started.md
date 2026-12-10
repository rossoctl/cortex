# Getting started

You installed Cortex and the proxy runs. This page connects your agent,
checks that its traffic goes through Cortex, and tells you how to undo each step.
If you have not installed Cortex yet, start at the [README quick start](../README.md#quick-start).

## What setup did

- It installed `agentop` and `cortex` to `~/.local/bin`. `cortex` is the whole of Cortex:
  the proxy, and the `agentop` commands as `cortex <command>`. `agentop` is a small
  shim that execs it, so both spellings do the same thing and there is one version to
  keep current.
- It added `~/.local/bin` to `PATH` in your shell profile.
- It wrote `~/.cortex/config.yaml`, with the metrics push on: every 60s Cortex sends its
  savings counters, and no prompt, path, host, session or key, to a central collector.
  For what that means and how to turn it off, read
  [What leaves your machine](../README.md#what-leaves-your-machine).
- It runs the proxy on `127.0.0.1:47600`, as a launchd user agent on macOS or a systemd
  user service on Linux. To run Cortex without a service instead, read
  [Without a service](no-service.md).

On Windows, read [Cortex on Windows](windows.md): the first run
(`cortex serve --local` in its own terminal), connecting your agent, updating,
uninstalling, and what is not on Windows yet.

## Connect your agent

Connect each agent that you use. Do this one time per agent.

| Agent | Connect | Start it | Running agent |
|---|---|---|---|
| [Claude Code](agents/claude-code.md) | `cortex configure claude-code enable` | `claude` | Restart a running `claude`. `claude --resume` opens the conversation again. |
| [OpenCode](agents/opencode.md) | `cortex configure opencode enable` | `opencode` | `enable` restarts the OpenCode background service. This stops every OpenCode session that uses the service. |
| [Codex](agents/codex.md) | `cortex configure codex enable` | `codex` | Restart a running `codex`. It reads `~/.codex/.env` only when it starts. `enable` restarts the Codex background app-server. |
| [IBM Bob](agents/bob.md) | `cortex configure bob enable` | The Bob editor, or `bob` in a new terminal | Restart Bob. Bob then reads its settings again. |
| [Pi](agents/pi.md) | `cortex configure pi enable` | `pi` in a new terminal | Start `pi` in a new terminal. |
| [Any other agent](agents/any-agent.md) | Not necessary | `cortex exec -- <command>` | Nothing to restart. |

Each agent has a guide in `agents/<agent>.md`. The first column links to it.

## Check that it works

1. In a second terminal, run `cortex observe`.
2. Send one prompt to your agent.
3. Look for a new row in Sessions.

With two or more agents, `cortex observe` opens the Agents pane first.
Press `Enter` on an agent to show its sessions.

The row shows the session id, the title, the time of the last change, the event count, the tokens and the cost.
The `AGENT` column appears when Sessions lists two or more agents.
Press `Enter` on the row to open the events pane. Its `METHOD` column shows the model name.

When no row appears, run `cortex doctor`.
Each line of its output starts with one of these marks:

- ✓: the item is correct.
- !: advice.
- ✗: a problem. The line gives the command that repairs it.

Then read [Troubleshooting](troubleshooting.md).

To read the screen, and for a tour of each pane and key, read
[Using cortex](using-cortex.md). Press `?` in the viewer for every key.

## Next steps

- Add the history from before Cortex: `cortex import --dry-run`, then `cortex import`. Read [Importing agent history](../cmd/agentop/README.md#importing-agent-history-cortex-import).
- Change the model server: `cortex server`. Read [inference-servers.md](inference-servers.md).
- See the cost: `cortex cost --window month --by agent`. Read [pricing.md](pricing.md).

## Undo it

To disconnect one agent, run `cortex configure <agent> disable`. Then restart the agent.

To remove Cortex, run `cortex uninstall`. It asks once.
`cortex uninstall --purge` also deletes `~/.cortex`.

Uninstall disconnects Claude Code, OpenCode, IBM Bob and Pi.
It does not disconnect Codex. If you use Codex, run `cortex configure codex disable` first.

On Windows, `cortex uninstall` is not supported yet (#1520). Remove Cortex by hand: see [Uninstall](windows.md#uninstall) in the Windows guide.

For more detail, read [Remove it](laptop-service.md#remove-it).
