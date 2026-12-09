# Running a portable Cortex and your agent in nono sandboxes

[nono](https://nono.sh) runs a program in a sandbox that the kernel enforces. This page
shows how to run Claude Code in a nono sandbox that can write only its own directory and
reach only a [portable Cortex](../README.md#try-it-without-installing), and how to run
that portable Cortex in a sandbox too.

For an installed Cortex, see [Running agents in a nono sandbox](nono-sandbox.md) instead.
The two setups are different: a portable Cortex has no `~/.cortex`, listens on ports
47800-47804, and gives the agent its CA through `cortex-portable exec`, so the agent's
profile needs no CA files and no `upstream_proxy`.

## Before you start

1. Install nono 0.82.0 or later.
2. Get the `cortex` binary and make a copy named `cortex-portable`, as
   [Try it without installing](../README.md#try-it-without-installing) shows. A copy with
   that name is always in portable mode, so no `--portable` flag is needed.
3. Get the profiles from this directory:
   - [`nono-claude-cortex-portable.json`](nono-claude-cortex-portable.json): Claude Code
     confined to one directory.
   - [`nono-extends-claude-cortex-portable.json`](nono-extends-claude-cortex-portable.json):
     Claude Code with your normal `~/.claude` login and settings. It needs the nono
     package `nolabs-ai/claude`: `nono pull nolabs-ai/claude`.
   - [`nono-cortex-portable.json`](nono-cortex-portable.json): the portable Cortex itself.

Use absolute paths in every command and in the profiles. Do not use `~` in a command:
when you start nono from a shell that is itself sandboxed, `~` and `$HOME` can name the
wrong directory.

## Choose an agent profile

| | `nono-claude-cortex-portable.json` | `nono-extends-claude-cortex-portable.json` |
|---|---|---|
| Files the agent can write | its working directory only, which is also its `HOME` | its working directory, and `~/.claude`, `~/.claude.json`, `~/.cache/claude` and the keychain, from the `nolabs-ai/claude` package |
| Your home directory | nothing is read | Claude Code's own files are read and written |
| Claude Code login | log in again; the login is kept in the working directory | your normal login |
| Network | the Cortex ports on loopback only: 47800, 47801 and 47802 | open: a tool that ignores `HTTPS_PROXY` can connect around Cortex |

Use `nono-claude-cortex-portable.json` unless you need your existing Claude Code login
and settings.

## Edit the profiles

The agent profiles must be able to read Claude Code, and where it is depends on how you
installed it. To see yours, run `realpath "$(command -v claude)"`, and for an npm install,
`npm config get prefix`.

| How Claude Code is installed | Where it is | `nono-claude-cortex-portable.json` | `nono-extends-claude-cortex-portable.json` |
|---|---|---|---|
| npm, with Node from nodejs.org or Intel Homebrew (prefix `/usr/local`) | `/usr/local/lib/node_modules/@anthropic-ai/claude-code` | nothing to change: its `read` entry is this path | nothing to change |
| npm, with Homebrew Node on Apple silicon (prefix `/opt/homebrew`) | `/opt/homebrew/lib/node_modules/@anthropic-ai/claude-code` | nothing to change: nono's `homebrew_macos` group reads `/opt/homebrew` | nothing to change |
| npm, with your own prefix (`npm config set prefix`), for example `/usr/local/npm-global` | `<prefix>/lib/node_modules/@anthropic-ai/claude-code`, linked from `<prefix>/bin/claude` | put `<prefix>/bin` and `<prefix>/lib/node_modules/@anthropic-ai/claude-code` in `read` | the same |
| Claude Code's native installer | `~/.local/share/claude/versions/...`, linked from `~/.local/bin/claude` | put `/Users/YOU/.local/bin` and `/Users/YOU/.local/share/claude` in `read`, with your home's absolute path | nothing to change: the `nolabs-ai/claude` package reads both |

For example, with the prefix `/usr/local/npm-global`:

```json
"read": [
  "/usr/local/npm-global/bin",
  "/usr/local/npm-global/lib/node_modules/@anthropic-ai/claude-code"
]
```

Both directories are needed: nono resolves `claude` through the `bin` link before it runs
it, and the package directory holds the program and the files beside it.

The profiles name no user's paths, and nothing else needs to change. The native installer
with the restrictive profile is the one case where a path in your home directory goes into
`read`: the profile excludes nono's `user_tools` group, which would grant all of
`~/.local`, so grant just those two directories.

## Run it

The commands below use `/Users/YOU/cortex-proxy` for the portable Cortex's directory,
`/Users/YOU/agent-box` for the agent's, and `/Users/YOU/nono` for the profiles. Replace
them with your own absolute paths.

### 1. Start the portable Cortex

In the directory where it keeps its files, under nono:

```sh
cd /Users/YOU/cortex-proxy
nono run --profile /Users/YOU/nono/nono-cortex-portable.json --allow-cwd -- ./cortex-portable
```

Or without nono: `./cortex-portable`. Then, in another terminal, check that it answers:

```sh
curl -s --noproxy '*' -o /dev/null -w '%{http_code}\n' http://127.0.0.1:47802/config
```

It prints `200`.

### 2. Run Claude Code, with the restrictive profile

Put a copy of `cortex-portable` in the agent's directory, because the agent's sandbox
cannot read the proxy's directory. Then start Claude Code through `exec`:

```sh
cd /Users/YOU/agent-box
nono run --profile /Users/YOU/nono/nono-claude-cortex-portable.json --allow-cwd -- \
  ./cortex-portable exec -- claude
```

And watch it from a third terminal, in the same sandbox:

```sh
cd /Users/YOU/agent-box
nono run --profile /Users/YOU/nono/nono-claude-cortex-portable.json --allow-cwd -- \
  ./cortex-portable observe
```

### 3. Or run Claude Code with the `nolabs-ai/claude` package

Start this from a shell whose `HOME` is your home directory, because the package's
grants, such as `~/.claude`, are relative to it:

```sh
cd /Users/YOU/agent-box
nono run --profile /Users/YOU/nono/nono-extends-claude-cortex-portable.json --allow-cwd -- \
  ./cortex-portable exec -- claude
```

```sh
cd /Users/YOU/agent-box
nono run --profile /Users/YOU/nono/nono-extends-claude-cortex-portable.json --allow-cwd -- \
  ./cortex-portable observe
```

`./cortex --portable exec -- claude` and `./cortex --portable observe` work the same way.

`exec` prints two notes. The first names the Cortex that it found. The second says that
the Cortex's CA file cannot be read from the sandbox, and that the agent trusts the CA
built into `cortex`. Both are expected.

## Check that Cortex reads the agent

`observe` shows the agent's session, with its tokens and cost. Also check the bridge's
report, outside the sandboxes:

```sh
curl -s --noproxy '*' http://127.0.0.1:47802/tls-bridge/unread | python3 -m json.tool
```

It must have no `naming` entry and no `program-refused` entry for the agent's program.

The restrictive profile opens 47801 so that `observe` can run inside it. The session API
on that port has no authentication and holds every session's prompts and completions, so
the agent can read them too. To keep the agent from them, remove `47801` from `open_port`
and run `observe` outside the sandbox.

## Why the profiles contain these entries

| Entry | Why |
|---|---|
| `workdir: readwrite` and `HOME`, `TMPDIR`, `XDG_*` set to `$WORKDIR` | the working directory is the only place the program writes, and the place it uses as its home |
| `network.block` with `open_port` 47800, 47801 and 47802 (confined agent) | the agent reaches the proxy, the session API for `observe`, and the stats port, from which `exec` takes the CA, and nothing else |
| no `network` block (proxy) | the proxy listens on loopback and connects to any host its clients name |
| `process_info_mode: allow_all` (proxy) | the proxy names the program behind each connection. nono's macOS sandbox does not let a process read other processes' executable paths, and without that the proxy cannot apply `os-trust-only` to Go programs. If it is not allowed, the proxy logs one warning, and `cortex doctor` reports it |
| `groups.exclude: user_tools, system_write_macos` | `user_tools` gives read access to `~/.local`, and `system_write_macos` gives write access to the `$TMPDIR` of the shell that starts nono. `/dev`, `/private/tmp` and `/private/var/folders` are granted directly instead |
| `__CF_USER_TEXT_ENCODING` in `allow_vars` | macOS frameworks read your text encoding when a process starts. Without this variable they read `~/.CFUserTextEncoding` from your real home directory |
| `unsafe_macos_seatbelt_rules: (deny user-preference-read)` | macOS frameworks also ask the preference service for global defaults. That read is not needed, so it is denied explicitly. The rule only takes access away |
| `suppress_save_prompt: ["/"]` | nono does not offer to grant a denied path after a run. Its denial summary still lists every denial |
| `CLAUDE_*` and `ANTHROPIC_*` in `allow_vars` (confined agent) | variables such as `ANTHROPIC_BASE_URL` and `ANTHROPIC_MODEL` pass in when your shell sets them. A key or token in your shell passes in too |
| `deny: $HOME/.cortex` (extends profile) | an installed Cortex's directory, with its configuration and keys, is not readable |

## Troubleshooting

| Symptom | Cause |
|---|---|
| `exec` says "using the installed Cortex on 127.0.0.1:47602" and then fails on the CA | no portable Cortex answers on 47802, so `exec` used an installed one. Start the portable Cortex, or update or stop the installed one |
| `observe` in a sandbox shows an empty Kubernetes namespace list | it cannot reach the session API on 47801: the profile does not open that port. Open it, or run `observe` outside the sandbox |
| After `claude -p`, "Cortex did not read claude.exe's traffic: claude.exe refused the bridge's certificate" | often only a connection that `claude -p` dropped when it exited, which Cortex reports as a refusal ([#2427](https://github.com/rossoctl/cortex/issues/2427)). Check the proxy log for `reason=client-hung-up` |
| nono exits with code 127, "execution still failed" | a `deny` entry covers the directory you started it from. A `deny` wins over the working directory's grant |
| macOS says it "could not verify" `cortex-portable` | the release binaries are not notarized yet. Run `xattr -d com.apple.quarantine cortex-portable` |
| The denial summary lists paths from another sandbox | when two nono sessions run at once, a session's summary can show the other's denials. Each session's own profile decides what it can do |

## Limits

- The confined agent's Claude Code keeps its login in its working directory. The profile
  gives no access to the keychain files, so you may need to log in on each run. To use an
  API key instead, set `ANTHROPIC_API_KEY` in the shell that starts nono.
- A local inference server, such as `http://127.0.0.1:4000`, is not reachable from the
  confined agent until you add its port to `open_port`.
- The portable CA is a test CA: its key is public. See
  [Try it without installing](../README.md#try-it-without-installing).
