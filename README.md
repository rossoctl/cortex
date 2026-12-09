# Cortex

**See and cut what your coding agent spends.** Every model call, tool call and dollar,
live, with a smaller context and a warm cache by default.

Claude Code · OpenCode · Codex · IBM Bob · Pi · any other agent.
One binary on macOS, Linux or Windows (preview). No Kubernetes, no account.

<img src="./docs/assets/cortex-demo.svg" width="100%"
     alt="A terminal installs Cortex with one command, and a second command points Claude Code at it. Three Claude Code sessions run in separate directories. In the viewer, the Timeline pane shows one session as it works: the main agent starts five subagents, their bars grow as they read files and run tools, they hand back one by one, and each row shows its tokens per second. Another session's events then list each tool call as its own row, and opening the Bash call shows its command and its test output.">

## Quick start

<!-- This install command is duplicated in the website's laptop quickstart:
     rossoctl/rossoctl → docs/get-started/laptop.md ("Step 1: install the program").
     Change both, or they drift — the --ref wording already did once. -->

```sh
curl -fsSL https://www.rossoctl.dev/cortex/install.sh | sh
```

On Windows (preview): `irm https://www.rossoctl.dev/cortex/install.ps1 | iex`, then
follow [Cortex on Windows](./docs/windows.md).

Then, in a new terminal:

```sh
cortex configure claude-code enable     # once — or opencode, codex, bob, pi
claude                                  # start (or restart) your agent as you always do
cortex observe                          # in another terminal: watch it live
```

`cortex` is Cortex's command. The older `agentop` spelling still works: it runs `cortex`.

To try it without a service, or without launchd or systemd, read
[Without a service](./docs/getting-started.md#without-a-service): `--install-only`,
then `cortex serve --local` in its own terminal, and `Ctrl-C` stops it.

**Next: [Getting started](./docs/getting-started.md)**. It shows what you should see, how to read the screen, and how to undo it.
Then read **[Using cortex](./docs/using-agentop.md)**: each task, with a screen and its keys.

Setup asks once before changing anything. If something looks wrong, `cortex doctor`
names the fix. A service install [updates itself](./docs/laptop-service.md#automatic-updates);
to update now, run `cortex update`. Can't reach
rossoctl.dev? The same script is [in this repo](https://raw.githubusercontent.com/rossoctl/cortex/main/scripts/install.sh).

To try Cortex without installing anything, see [Try it without installing](#try-it-without-installing).

## Try it without installing

**Portable mode: one binary, one directory.** Nothing goes in `$HOME`. No service runs,
and no settings file changes. It asks before it writes, and one command removes all of it.

You need no installer, only the `cortex` binary. Each
[release](https://github.com/rossoctl/cortex/releases) has one archive per platform,
named `cortex_<tag>_<os>_<arch>`: `.tar.gz` for macOS (`darwin`) and Linux, `.zip` for
Windows. For example, `cortex_v0.11.0-rc.1_darwin_arm64.tar.gz` is for an Apple silicon
Mac, and `cortex_v0.11.0-rc.1_linux_amd64.tar.gz` is for x86-64 Linux.

On macOS or Linux, download it and unpack just the binary, in one line. It does not
have to be on `PATH`: the commands below call it by its path, so put that path in
`CORTEX`.

```sh
mkdir -p ~/cortex && cd ~/cortex       # anywhere you keep tools
tag=v0.11.0-rc.1                       # the release you want
os=$(uname -s | tr A-Z a-z); arch=$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')
curl -fsSL "https://github.com/rossoctl/cortex/releases/download/$tag/cortex_${tag}_${os}_${arch}.tar.gz" | tar -xzf - cortex
CORTEX=~/cortex/cortex
```

`os` and `arch` pick this machine's archive: `darwin_arm64` on an Apple silicon Mac,
`linux_amd64` on x86-64 Linux, and so on.

On Windows, download the `.zip` from the release page, open it with Explorer (or
`Expand-Archive`), and take `cortex.exe` out of it. In PowerShell, set
`$CORTEX = "$HOME\cortex\cortex.exe"`, and run each command below as
`& $CORTEX --portable ...` rather than `"$CORTEX" --portable ...`.

Start it in the directory you want it to keep its files in. That can be any directory:
your project, or one made for it.

```sh
cd ~/my-project
"$CORTEX" --portable                    # shows what it will create, then asks
```

Then, in another terminal, send an agent through it, and watch it:

```sh
CORTEX=~/cortex/cortex
cd ~/my-project
"$CORTEX" --portable exec -- claude     # or any command: curl, node, python, bob
"$CORTEX" --portable observe            # in a third terminal: the live viewer
```

Next time, run `"$CORTEX" --portable` in the same directory. It reuses what it made and
starts. (With `cortex` on your `PATH`, plain `cortex --portable` does the same.)

`cortex --portable` writes **only** `./.cortex-portable/` in the directory you run it
from: the config, the session history and the cost ledger, and the certificate of the CA
it signs with. That CA is built into the binary, the same in every copy. **Its key is
public**: it is in every copy of the binary (and in this repository, marked as public test
material), so treat the CA as a test CA. The running binary never writes the key to disk. It listens on loopback only, on ports 47800-47804, in the
foreground. `Ctrl-C` stops it. Then:

```sh
"$CORTEX" --portable rm                 # deletes that directory, and nothing else
```

**From another directory, or from a sandbox.** `exec` and `observe` also work from a
directory where no portable Cortex was started, such as an agent's sandbox that can see
only its own directory. There they use the portable Cortex running on the default ports,
or, if none is, an installed Cortex, and they say which one and where its files are. The
agent's sessions are recorded there, not in the directory you run them from. To run the
agent, and the portable Cortex itself, in nono sandboxes, see
[Running a portable Cortex in nono sandboxes](./docs/nono-sandbox-portable.md).

```sh
cd ~/sandbox/agent-1                    # nothing of Cortex's in here
"$CORTEX" --portable exec -- claude
"$CORTEX" --portable observe
```

The agent needs to trust the Cortex's CA. When it cannot read the CA file in the
Cortex's directory, `exec` hands it a copy, deleted when the agent exits: the CA built
into the binary when that Cortex uses it, and otherwise that Cortex's own, read from it.
`"$CORTEX" --portable env` gives a shell the same CA, as a copy it can keep. The copies go
in a private directory of yours under `$TMPDIR`, or, where `$TMPDIR` cannot be written
(a sandbox limited to one directory), as `.cortex-ca-*` dotfiles in the working directory.
Only a Cortex of your own user is used: on a machine with other users, one of theirs
answering on these ports is refused.

**What trusting the built-in CA costs.** Its key is public, so a process that trusts it
can be fooled by anyone on its network path for any connection that does not go through
the proxy. Node's built-in `fetch`, for one, ignores `HTTPS_PROXY` unless
`NODE_USE_ENV_PROXY=1` is set. Portable mode is for trying Cortex with an agent; do not
use it for a process whose direct connections carry anything that matters.

If `~/.claude/settings.json` sets the CA paths (as `cortex configure claude-code enable`
does), Claude Code applies them over its environment. `exec -- claude` passes its own with
`--settings`, which wins, and says so. If the bridge still cannot read an agent's traffic,
`exec` says so when the agent exits.

**A copy named `cortex-portable` is always portable.** Run `cp cortex cortex-portable`.
Then `cortex-portable` starts, `cortex-portable exec -- claude` sends an agent through it,
and `cortex-portable rm` removes it, with no flag. That name refuses `--portable=false`;
run `cortex` to reach an install. A symlink with that name also turns portable mode on,
but it cannot update itself: an update would replace the link's target, which may be an
installed cortex. To turn a link into a copy, remove the link first
(`rm cortex-portable && cp cortex cortex-portable`), because `cp` onto an existing link
writes through it to the target.

**`export CORTEX_PORTABLE=true`** asks for portable mode as the flag does, for a shell
where every `cortex` should be the portable one. An explicit `--portable=false` on the
command line wins over it, so one command can still reach an install.

**Ports in use?** Pass `--portable-port-base 47900` on the FIRST run in a directory to
move all five ports at once. That is also how a second project directory gets its own
portable Cortex. The ports are written into `.cortex-portable/config.yaml`, so a later run
keeps them, and refuses a different `--portable-port-base` instead of ignoring it. To move
an existing directory, delete just that file and start with the new base. The config is
made again, and the session history, cost ledger and CA beside it are kept.

**Updates are offered, never installed unattended.** No package manager stands behind a
portable binary, so about once a day a run looks for a newer release and **offers** it. A
release is offered only once it is 6 hours old, so one that might still be withdrawn
does not reach you. To update by hand:

```sh
"$CORTEX" --portable update --check     # exit 0: current; 10: a newer release is out
"$CORTEX" --portable update             # install the newest release, after asking
"$CORTEX" --portable update --list      # published releases, newest first (no candidates)
"$CORTEX" --portable update --to v0.11.0-rc.1   # one exact release, older or a candidate
"$CORTEX" --portable update --force     # no question and no 6-hour wait (CI, a retry)
```

It checks the download's SHA-256 against the release's `checksums.txt` and its build
provenance against the release workflow, then replaces the binary at `$CORTEX`, keeping
the previous one as `$CORTEX-old`. It writes nothing outside the portable directory
except that binary. A `"$CORTEX" --portable` already running keeps the old version until
you restart it. It will not replace an installed cortex (the one on your `PATH`, or
`~/.local/bin/cortex`): `cortex update` updates an install. On Windows, run it as
`& $CORTEX --portable update`.

| | Portable | Installed |
|---|---|---|
| Writes | one directory you approve | `~/.cortex`, your shell profile, each agent's settings file |
| Runs | in the foreground, until `Ctrl-C` | as a service, across logouts |
| Agents | one at a time, through `exec` | every agent, every session |
| Updates | offered, never unattended | automatic |
| Removing it | `cortex --portable rm` | `cortex uninstall` |

## What you can do with it

**See where your tokens go.** Every session's tokens, cost and context fill, live.
Open one to read the whole conversation, and the tool list it re-sends every turn.

```sh
cortex observe
cortex cost --window month --by agent
```

**Spend less.** Cortex makes each request's context smaller and keeps the prompt
cache warm. `cortex observe` shows what it saved.
[How it works and how to turn it off](./docs/plugin-catalog.md#plugins-on-a-laptop).

**Bring in your history.** Used your agent before Cortex? `cortex import` adds its
past sessions and their cost from the transcripts on disk. Run `cortex import --dry-run`
first to count them. See [Importing agent history](./cmd/agentop/README.md#importing-agent-history-cortex-import).

**See where a session's time went.** Press `T` on a session in `cortex observe`.
The timeline shows the main agent and each subagent on one time axis: model time,
tool time, retries, and the time the agent waited on you. It also shows each host
that the session called, and its errors. See [Using cortex](./docs/using-agentop.md).

**Switch any agent to another inference server.** Provider down, or your team
has its own gateway? Point the agent at another server without changing the
agent's settings: a LiteLLM gateway, a provider's API, or a model on your own
machine.

```sh
cortex server add work https://llm.example.com --main opus --helper haiku    # once; asks for the key
cortex server use work --agent claude-code                                   # new sessions go there
```

After the `add`, you can also switch in `cortex observe`: press `A` for the
agents, then `S` on one.

Guides: [inference servers](./docs/inference-servers.md) · [pricing](./docs/pricing.md)

**All that the viewer can do, with a screen and the keys for each task:
[Using cortex](./docs/using-agentop.md).** It shows the timeline, the events and
their details, spend by model and by agent, search, and the plugins that run.

## How it works

<!-- Two copies of one drawing, so it follows the reader's GitHub theme. They differ
     only in their <style> block: change the shapes or the text in both. -->
<picture>
  <source media="(prefers-color-scheme: dark)" srcset="./docs/assets/cortex-architecture-dark.svg">
  <img src="./docs/assets/cortex-architecture.svg" width="100%"
       alt="Your coding agent sends its traffic through Cortex, a local process. Cortex's TLS bridge decrypts it with your own CA, the plugin pipeline parses the model, tool and agent calls, and the request goes on, re-encrypted, to the model or tool server it was meant for. The session store records each session, its tokens and its cost to ~/.cortex, and cortex observe reads it over the session API.">
</picture>

Cortex runs on your machine, between your agent and the servers it calls. Cortex decrypts the traffic with a CA made
on your machine, runs it through a pipeline of plugins, and sends it on re-encrypted.
[Running Cortex](./docs/laptop-service.md) covers each piece.

## Supported agents

| Agent | Connect it | |
|---|---|---|
| **Claude Code** | `cortex configure claude-code enable` | [Guide](./docs/agents/claude-code.md) |
| **OpenCode** | `cortex configure opencode enable` | [Guide](./docs/agents/opencode.md) |
| **Codex** | `cortex configure codex enable` | [Guide](./docs/agents/codex.md) |
| **IBM Bob** | `cortex configure bob enable` — the editor and the `bob` shell command both | [Guide](./docs/agents/bob.md) |
| **Pi** | `cortex configure pi enable` | [Guide](./docs/agents/pi.md) |
| **Any other agent** | `cortex exec -- <command>` | [Guide](./docs/agents/any-agent.md) |

`cortex configure <agent> status` checks one agent, and `disable` undoes it.

## Your data

- **Local only.** Cortex listens on `127.0.0.1`. It contacts the servers your agent asks
  for, or the one you route it to. What else it sends, and to where, is in
  [What leaves your machine](#what-leaves-your-machine).
- **Your own CA,** created locally in `~/.cortex/ca`. Never added to a keychain by Cortex.
- **Bad certificates aren't intercepted.** When a server's certificate fails, Cortex
  leaves that connection encrypted end to end.
- **Changes requests by default** to make the context smaller
  ([context-guru](./docs/plugin-catalog.md#plugins-on-a-laptop)). Set its `on_error: observe`
  to only measure.
- **History on disk** in [`~/.cortex/sessions`](./docs/laptop-service.md#session-history-is-kept-in-cortexsessions)
  and `~/.cortex/cost`. `cortex uninstall` removes Cortex;
  `--purge` also deletes `~/.cortex`.

## What leaves your machine

- **Savings metrics go to a central collector.** Every 60s Cortex pushes its counters (tokens
  and dollars saved, request counts and timings, by model) to
  `https://cortex-central.apps.epoc001.ete14.res.ibm.com/cortex`. No prompt, path, host,
  session or key is sent. It is on in the built-in config, and the installer, `cortex setup`
  and `cortex serve --local` say so when they write that config.
  [Details](./docs/laptop-service.md#the-metrics_push-configuration).
  - To turn it off: in `~/.cortex/config.yaml`, set `metrics_push.enabled: false`, then
    on macOS and Linux, run `cortex service restart`
    ([without a service](./docs/getting-started.md#restart-cortex-without-a-service), restart it yourself).
  - To turn it back on: set `metrics_push.enabled: true`, and restart the same way.
  - On Windows, see [Metrics push](./docs/windows.md#metrics-push).
- **Cortex's own calls:** LiteLLM's public [price list](./docs/pricing.md), hourly
  (`pricing.bundled: false` turns it off), the model list of any server you add, and
  the context-guru model calls and the cache keep-alive pings, on your agent's own key.

## Beyond the laptop

The same binary runs as a Kubernetes sidecar: a verifiable identity per workload, the
right credentials for each downstream call (**AuthBridge**), guardrails, egress control
and spend caps. Start with [Running Cortex in Kubernetes](./docs/kubernetes.md).

The same binary also runs on a remote machine — a VM, a home server, a pod — with
`cortex observe` connecting over an encrypted tunnel. See
[Running Cortex on a remote machine](./docs/remote.md).

## Learn more

[Getting started](./docs/getting-started.md) · [Using cortex](./docs/using-agentop.md) · [Troubleshooting](./docs/troubleshooting.md) · [All docs](./docs/README.md)

[cortex reference](./cmd/agentop/README.md) ·
[plugin catalog](./docs/plugin-catalog.md) · [script plugins](./docs/script-plugin.md) ·
[install stats](https://rossoctl.github.io/cortex/install-stats/) (from GitHub's download counts, no telemetry)

Something broke? Tell us with the **Laptop feedback** form under
[new issue](https://github.com/rossoctl/cortex/issues/new/choose), or on
[Slack](https://ibm.biz/rossoctl-slack). A half-finished install with the error pasted
in helps more than a polished report never sent. To contribute, see
[CONTRIBUTING.md](./CONTRIBUTING.md); to report a vulnerability, [SECURITY.md](./SECURITY.md).

Licensed under [Apache 2.0](./LICENSE).
