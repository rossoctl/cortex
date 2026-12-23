# Portable mode

**Portable mode: one binary, one directory.** Nothing goes in `$HOME`. No service runs,
and no settings file changes. It asks before it writes, and one command removes all of it.

You need no installer, only the `cortex` binary. Download the archive for your system
from the [Releases page](https://github.com/rossoctl/cortex/releases/latest):

| System | File |
|---|---|
| Mac, Apple silicon (M1 or newer) | `cortex_<version>_darwin_arm64.tar.gz` |
| Mac, Intel | `cortex_<version>_darwin_amd64.tar.gz` |
| Linux, x86-64 | `cortex_<version>_linux_amd64.tar.gz` |
| Linux, Arm 64-bit | `cortex_<version>_linux_arm64.tar.gz` |
| Windows, x86-64 (preview) | `cortex_<version>_windows_amd64.zip` |
| Windows, Arm (preview) | `cortex_<version>_windows_arm64.zip` |

Each archive holds the `cortex` binary (`cortex.exe` on Windows). The other archives on
the page (`agentop`, `cortex-gateway`, `cortex-cpex`, `cortex-hostegress`) are not needed
here.

On macOS or Linux, download `checksums.txt` from the same release into the folder that holds
the archive, check the archive, and unpack the binary from it. Set `f` to the name of the
file you downloaded; the example is for an Apple silicon Mac. On Linux, use `sha256sum -c` in
place of `shasum -a 256 -c`. `~/cortex` can be any folder you keep tools in. The binary does
not have to be on `PATH`: the commands below call it by its path, in `CORTEX`.

```sh
f=cortex_v0.11.0_darwin_arm64.tar.gz
cd ~/Downloads
grep "/$f\$" checksums.txt | shasum -a 256 -c &&
  mkdir -p ~/cortex && tar -xzf "$f" -C ~/cortex cortex
CORTEX=~/cortex/cortex
"$CORTEX" --version
```

The check must print `OK`, and only then is the binary unpacked. If it prints anything
else, stop and download the file again. The last line checks that the binary runs: it
prints `cortex` and the version.

On a Mac, if it says it could not verify `cortex`, run
`xattr -d com.apple.quarantine ~/cortex/cortex` once: the binaries are not notarized yet.

On Windows, open the `.zip` you downloaded with Explorer (or `Expand-Archive`), and take
`cortex.exe` out of it. In PowerShell, set `$CORTEX = "$HOME\cortex\cortex.exe"`, and run
each command below as `& $CORTEX --portable ...` rather than `"$CORTEX" --portable ...`.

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

**Read what it recorded.** These commands read the portable Cortex, as they read an
installed one:

```sh
"$CORTEX" --portable cost --window 7d   # what it spent; --by model, agent, project, ...
"$CORTEX" --portable report sessions    # the sessions table, as text
"$CORTEX" --portable export --out s.jsonl   # its sessions, without their content
"$CORTEX" --portable norecord ID        # erase one session (--yes to do it)
"$CORTEX" --portable pricing            # the rates it charges with
"$CORTEX" --portable pipeline get       # the plugins it runs, in order
"$CORTEX" --portable import             # import agent transcripts into it
"$CORTEX" --portable export-content --list   # sessions to export with their content
```

**Change it.** These change files inside `./.cortex-portable/` only, and the running
proxy reloads them:

```sh
"$CORTEX" --portable server             # the inference servers; add, use, remove (--help)
"$CORTEX" --portable pipeline enable NAME   # turn a plugin on; disable turns it off
"$CORTEX" --portable tools scan --write .cortex-portable/config.yaml   # trim unused tools
"$CORTEX" --portable script install NAME   # a script plugin, in .cortex-portable/plugins/
```

**Scripts run only when you say so, each start.** A script plugin runs as you, on every
request, and a `.cortex-portable/` folder can arrive with a repository or a download, scripts
and all. So when the portable Cortex starts and finds scripts in its `plugins/`, it lists
them and asks before running any. `--portable-scripts` runs them without asking; `--yes`
does not. With nobody to answer, as under a service manager or in CI, they stay off for the
whole run, and so does a script added to the folder while it runs.

**Check it.** `"$CORTEX" --portable doctor` checks this directory's portable Cortex: its
`portable.json`, whether its proxy and session API answer on its ports, its CA, what the
proxy passes through unread (and why it cannot name a client, under a sandbox), and when
it last looked for a newer release. It changes nothing.

In `"$CORTEX" --portable observe`, `e` edits the pipeline in `.cortex-portable/config.yaml`
and `O` turns a plugin on or off there, `r` names a session (`session-metadata.json`) and
`y` saves an event to a file (`agentop-events/`), all inside `.cortex-portable/`. With a
Cortex borrowed from another directory (see below) they stay off: there is no portable
directory here to write to. The content export reads its redaction lists
(`redact-names.txt` and the others) from `.cortex-portable/` instead of `~/.cortex`.
`--portable rm` deletes them with the rest of the directory, so keep a copy elsewhere of
any list you wrote by hand.

Commands that manage an installed Cortex under `~/.cortex`, such as `setup`, `service`,
`uninstall` and `configure`, are refused in portable mode
([#2474](https://github.com/rossoctl/cortex/issues/2474) tracks the rest).

**From another directory, or from a sandbox.** `exec`, `env`, `observe`, `cost`,
`report`, `export`, `export-content`, `norecord`, `pricing`, `pipeline get` and `import`
also work from a directory where no portable Cortex was started, such as an agent's
sandbox that can see only its own directory. There they use the portable Cortex running
on the default ports, or, if none is, an installed Cortex, and they say which one and
where its files are. The agent's sessions are recorded there, not in the directory you
run them from. `server`, `pipeline enable` and `disable`, `script` and `doctor`, and `e`,
`O`, `r` and `y` in `observe`, change or check this directory's own `.cortex-portable/`,
so they need the directory the portable Cortex was started in (`server`,
`pipeline enable` and `disable` take `--config PATH` to name a config instead; `script`
has no plugins folder anywhere else). To run the agent, and the portable Cortex itself,
in nono sandboxes, see
[Running a portable Cortex in nono sandboxes](./nono-sandbox-portable.md).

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
