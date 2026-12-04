# Getting started

This page takes you from install to a first prompt that goes through Cortex.
It also tells you how to undo each step.

## Install

Run this command:

```sh
curl -fsSL https://www.rossoctl.dev/cortex/install.sh | sh
```

Setup lists what it will change and asks once (`Continue? [Y/n]`).
It does these steps:

- It installs `agentop` and `cortex` to `~/.local/bin`. `cortex` is the whole of Cortex:
  the proxy, and the `agentop` commands as `cortex <command>`. `agentop` is a small
  shim that execs it, so both spellings do the same thing and there is one version to
  keep current.
- It adds `~/.local/bin` to `PATH` in your shell profile.
- It writes `~/.cortex/config.yaml`, with the metrics push on: every 60s Cortex sends its
  savings counters, and no prompt, path, host, session or key, to a central collector. Setup
  says so under its config row, with how to turn it off
  ([What leaves your machine](../README.md#what-leaves-your-machine)).
- It runs the proxy on `127.0.0.1:47600`, as a launchd user agent on macOS or a systemd user service on Linux.
  To try Cortex without a service, or to run it without launchd or systemd, read
  [Without a service](#without-a-service).

To skip the question, add `--yes`:

```sh
curl -fsSL https://www.rossoctl.dev/cortex/install.sh | sh -s -- --yes
```

When setup is done, open a new terminal. The new terminal reads the new `PATH`.

### Windows (preview)

`install.sh` and `cortex setup` don't run on Windows yet (#1520). In PowerShell, run:

```powershell
irm https://www.rossoctl.dev/cortex/install.ps1 | iex
```

It writes `~/.cortex/config.yaml` with the same metrics push on, and says so. To write it with
the push off, set `$env:CORTEX_NO_METRICS_PUSH = '1'` before the one-liner
([Metrics push](windows.md#metrics-push)).

Then follow [Cortex on Windows](windows.md): the first run (`cortex serve --local` in its own terminal), connecting your agent, updating, uninstalling, what is not on Windows yet, and troubleshooting.

## Without a service

A service suits daily use: it starts the proxy at login, and it installs new releases on its own.
For a first look, or on a machine where you do not want a service, run Cortex one of
these two ways.

### Try it in a terminal

Nothing runs on its own this way. `Ctrl-C` stops Cortex.

1. Install the binaries and `PATH` only:

   ```sh
   curl -fsSL https://www.rossoctl.dev/cortex/install.sh | sh -s -- --install-only
   ```

   This writes no config, installs no service and starts nothing. Open a new terminal.
2. Start the proxy:

   ```sh
   cortex serve --local
   ```

   If `~/.cortex/config.yaml` does not exist, it writes it, with the metrics push on, and
   prints what the push sends and how to turn it off. It listens on `127.0.0.1:47600`.
   Leave this terminal open.

   To write the config with the push off, run `cortex serve --local --metrics-push=off`
   the first time. The flag applies only to a new config.
3. In a second terminal, [connect your agent](#connect-your-agent) and start it.
   To send one session only, without changing any settings, run `cortex exec -- <command>`.
4. In a third terminal, run `cortex observe`.

**Start `cortex serve --local` before your agent.** A connected agent sends its traffic
to Cortex, so while Cortex is not running, the agent's requests fail. Start
`cortex serve --local` again, or disconnect the agent with
`cortex configure <agent> disable` and restart the agent.

Nothing installs new releases this way. To update, stop Cortex with `Ctrl-C`, run the
install command from step 1 again, with `--install-only`, and start `cortex serve --local`
again. Do not use `cortex update` here: once `~/.cortex/config.yaml` exists, it runs a
full setup, which installs a service.

To undo it, press `Ctrl-C`, disconnect each agent, and run `cortex uninstall`
(see [Undo it](#undo-it)).

### Keep it running without a service

Add `--no-service` to the install command:

```sh
curl -fsSL https://www.rossoctl.dev/cortex/install.sh | sh -s -- --no-service
```

Setup does each step in [Install](#install), but it does not install a service.
It runs the proxy in the background as `cortex --local --supervise`.
The process id is in `~/.cortex/proxy.pid`, and the output goes to `~/.cortex/proxy.log`.

- The `--supervise` parent restarts the proxy after a crash.
- Nothing starts it again after a reboot or at login. To start it, run
  `cortex setup --no-service`.
- Nothing installs new releases. Run `cortex update` to update, while the proxy runs.
- To stop it, run `kill $(cat ~/.cortex/proxy.pid)`. `install.sh --stop` and
  `cortex uninstall` also stop it.
- `cortex update` and `cortex doctor` know that Cortex runs without a service while
  `~/.cortex/proxy.pid` is there. Then `cortex update` keeps `--no-service`, and so do
  the fixes that doctor names, so neither installs a service. `install.sh --stop`
  deletes that file, so after it, both install a service. Start Cortex again with
  `cortex setup --no-service` first.

The same rule applies here: while the proxy is stopped, a connected agent's requests fail.

### Restart Cortex without a service

Some pages say to run `cortex service restart` after a change, because Cortex reads some
settings only when it starts. Without a service, that command restarts nothing.
Restart Cortex this way instead:

- In a terminal: press `Ctrl-C` where `cortex serve --local` runs, and run it again.
- In the background: run `cortex setup --no-service --restart`. It stops the background
  proxy, waits for it to exit, and starts it again. Do not run `kill` and then
  `cortex setup --no-service` back to back: setup can find the old proxy still running,
  start nothing, and leave no Cortex once it exits.

The same goes for `cortex service stop` and `cortex service start`: stop or start Cortex
in the way that matches how you run it.

### Move to a service later

Run the install command again, without `--no-service`.
Setup stops the background proxy in `~/.cortex/proxy.pid` and installs the service in its place.
It does not stop a `cortex serve --local` in a terminal: press `Ctrl-C` there first.
If a later step fails, setup removes the service and starts the background proxy again.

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

## Read the screen

This is the Sessions pane at 100 columns:

```
cortex · http://127.0.0.1:47601
LAST 1H    TODAY   7 DAYS    MONTH
  $4.04   $18.80  $216.44  $703.18
────────────────────────────────────────────────────────────────────────────────────────────────────
 SESSION   TITLE              UPDATED           EVENTS      TOKENS        COST      SAVED~  CTX(1M)
 567-89ab  …src/append-spans  3s ago                42       48.2k       $0.12       $0.01  ████░░░
 890-cdef  weather-agent      18m ago               15        1.2k      <$0.01           —  ▏░░░░░░
 321-0fed                     42m ago                7        2.9k           —           —  ██░░░░░
 default                      1h ago                 8           —           —           —        —

● connected  2.1 events/sec   feedback: https://github.com/rossoctl/cortex/issues/new/choose
[↵] drill  [u] usage  [$] spend  [/] search  [?] keys  [q] quit
```

- The band `LAST 1H`, `TODAY`, `7 DAYS`, `MONTH` shows what your agents spent in each time span.
- `SESSION` shows the session id, cut short.
- `TITLE` shows the conversation title.
- `UPDATED` shows the time since the last event.
- `EVENTS` shows the event count.
- `TOKENS` and `COST` show the totals for the full session.
- `SAVED~` shows what the context operators saved.
- `CTX(1M)` shows how full the context was on the last turn, against a window of one million tokens.
- The footer shows the connection state and the keys.

| Key | Action |
|---|---|
| `↑` / `↓` | Move between rows |
| `Enter` | Open the row |
| `Esc` | Go back |
| `/` | Search the pane |
| `?` | Show every key |
| `$` | Open the spend breakdown, by model, endpoint or agent |
| `u` | Open the usage charts |
| `T` | Open the timeline of the highlighted session |
| `A` | Open the per-agent breakdown |
| `q` | Quit |

Press `?` for every key.
For more detail, read [Keybindings](../cmd/agentop/README.md#keybindings).
More: [Using cortex](using-agentop.md).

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
