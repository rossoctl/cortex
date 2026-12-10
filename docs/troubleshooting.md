# Troubleshooting

This page lists problems that a laptop install can have, and the fix for each.

## Run `cortex doctor` first

`cortex doctor` runs the checks that setup runs, and checks of its own.
It changes nothing.
It prints the fix for each problem that it finds.
Each line of its output starts with one of these marks:

- ✓: the item is correct.
- !: advice.
- ✗: a problem. The line gives the command that repairs it.

Exit status 0 means that there is nothing to fix.
Exit status 1 means that there is something to fix.

## Install

### Can't reach rossoctl.dev

The same install script is [in this repo](https://raw.githubusercontent.com/rossoctl/cortex/main/scripts/install.sh).
Download it and run it as you would the one served from rossoctl.dev.

### `cortex: command not found`

The same answer covers `agentop: command not found`.
Setup puts both binaries in `~/.local/bin`. If that is not on your PATH, adding it to
your shell profile is one of the changes its consent screen lists: `~/.zshrc` for zsh,
and for bash the first of `~/.bash_profile`, `~/.bashrc` and `~/.profile` that exists
(a new `~/.bash_profile` if none does). New terminals pick it up, and for the one you
are in:

```sh
export PATH="$HOME/.local/bin:$PATH"
```

With `--no-modify-path`, or a shell it has no profile for (fish, sh), setup edits
nothing and prints an `export PATH=` line for you to add yourself.

To undo, delete the two lines setup marked in your profile (the first starts
`# added by Cortex`). `cortex uninstall` removes them too, unless other tools in
`~/.local/bin` still need them.

### Restricted environments (sandboxes, no launchd session)

Some environments cannot manage services at all — a sandboxed shell, a session without
a usable launchd domain, CI. Setup asks the supervisor before it changes anything, and
where it cannot be used, runs the proxy in the background instead, as
`cortex --local --supervise`. Its consent screen says so:
`unsupervised · won't restart after a reboot — launchd can't be used here`.
`--no-service` makes the same choice on purpose. The `--supervise` parent restarts the
proxy after a crash, but nothing brings it back at login. Setup's last lines name the
stop command, `kill $(cat ~/.cortex/proxy.pid)`, and `cortex uninstall` stops it too.

`cortex service install`, run there by hand, detects this before writing anything and
tells you so, rather than failing at `launchctl bootstrap` with `Input/output error`.

You can also run Cortex in a terminal of its own, unsupervised. That is a first-class way
to run Cortex on any machine, not only a workaround here.
[Without a service](no-service.md#without-a-service) covers it, and `--no-service`.

```sh
cortex serve --local         # in its own terminal, or backgrounded
cortex observe               # the viewer, in another terminal
```

What you give up that way: no restart after a crash, and nothing brings it back at
login. Stop it with `kill $(pgrep -f '^([^ ]*/)?cortex( serve( .*)?| -.*)$')` — there is no service to stop.
The pattern matches the proxy and not a command. Every command runs as
`cortex <command>` now, and a bare `cortex` is the viewer (except on a moca host, where
the `MOCA_EGRESS_CONTROL_SOCK` socket makes a bare `cortex` the proxy) — so matching the
binary name alone would also kill your viewer or a `cortex exec` session.

Two assumptions that do not hold in such environments, and what happens:

| Assumption | If it does not hold |
|---|---|
| `launchctl` can manage the user domain | Setup runs the proxy in the background, as above. `service install` stops early and prints the command above |
| `$HOME` is your login home | launchd never scans `$HOME/Library/LaunchAgents`, so the service cannot start at login. `service install`, and setup through it, warn and continue; crash recovery still works while you are logged in |

## My agent does not show in the viewer

### Why traffic disappears from the viewer

One limit by default, and it is not a clock:

| Limit | Default | Effect |
|---|---|---|
| `session.max_events` | **unset — unlimited** | when set: oldest events drop, the session stays |
| `session.max_sessions` | 100 | whole sessions evicted, least-recently-used first |

- `max_events` no longer defaults to a cap at all, so a session does not lose its oldest
  rows while it is alive. It used to trim to 500 per bucket, which made the store lossy on
  exactly the sessions worth reading — a long run dropped the beginning of its own story,
  and the trim point was invisible from the timeline. Set it, and it is **per bucket**: each
  session gets its own allowance rather than sharing one ring with every other session on
  the machine.
- With `max_events` unset, `max_sessions` bounds how many sessions are kept and nothing
  about how large one gets. A single session that never ends grows until the process does;
  that is the case to set `max_events` (or a `session.ttl`) for. Repeated message text is
  stored once per session rather than once per turn, which cut heap by 10.4x on a
  300-turn measurement — so "5000 events" costs far less than multiplying by a request
  size suggests, but it is not free.
- The viewer fetches the **most recent** 500 events of a session, not all of them, and says
  so in the events footer (`· N older not fetched`). A session's whole history can be a
  gigabyte of JSON; asking for it took 17s and timed out at 10, which showed up as an
  events pane holding only what arrived after you opened it.
- Opening a session no longer costs the proxy memory. The snapshot response is written one
  event at a time, so serving it takes heap proportional to a single event; it used to be
  encoded whole before the first byte went out, which meant a couple hundred megabytes of
  resident memory per session you opened, kept for the life of the process. If you are
  looking at an older build and wondering why RSS climbs in steps as you browse rather
  than as traffic arrives, that is why — one step per <kbd>Enter</kbd>.
- `max_sessions` is **reachable in normal use**, which it effectively was not before.
  Every `claude` invocation mints a new bucket, so the 101st session on a busy machine
  evicts the least-recently-updated one — whole session and all. If an older session has
  vanished from the viewer entirely rather than just losing its oldest rows, this is why.
  Raise `session.max_sessions` if you work across many sessions and want them to stay.

  This cap is also the only thing bounding the churn described above: because bucket names
  are unauthenticated, anything sending unfamiliar ids consumes the same 100 slots and
  evicts real sessions. Raising the cap trades eviction for memory; it does not remove the
  effect. On a laptop the only thing minting ids is your own tooling, so in practice this
  reads as a capacity setting — it stops reading that way on a proxy several clients share.

Sessions do **not** expire on time. They used to, after 30 minutes idle, which read as
data loss — traffic vanished because you stepped away, not because anything overflowed.
Set `session.ttl` (e.g. `30m`) if you would rather raw prompts not sit in memory
indefinitely.

The store is in memory only, so a restart clears it regardless. Both `session.*` limits
need a restart to change — they are not hot-reloaded. Cost totals survive a restart, and on a
local install so do the sessions themselves, in the session archive. See [Cost history](laptop-service.md#cost-history-is-written-to-cortexcost) and [Session history](laptop-service.md#session-history-is-kept-in-cortexsessions).

### Everything shows as `tunnel` and no plugin ever runs

`cortex observe` shows rows like this, with `tunnel` in ACTION and no method:

```
18:00:02  out  req  tunnel  client-rejected-ca   ete-litellm.example.com
```

The reason is in the PLUGIN column. `client-rejected-ca` means that client refused
the bridge certificate, so nothing downstream can read the traffic. There are two
causes, and they need different fixes.

**The usual one: the client started before the CA existed.** CA files are read once
at startup, so an agent already running when Cortex was first installed — or when
`~/.cortex` was deleted and recreated — is holding a different CA, or none.

The proxy log names the offender, the cutoff, and which CA is actually in force. When
Cortex knows which program opened the connection, the line also has `program=`, its
executable. When that program runs under an agent, `agent=` names the agent's executable:

```sh
grep 'client-rejected-ca' ~/.cortex/proxy.log
# ... client=127.0.0.1:58041 ... program=/usr/bin/python3 agent=/Users/you/.local/bin/claude
#     ca_not_before=2026-09-09T17:11:39-04:00
#     ca_fingerprint=CD:19:CD:2C:... ca_file=/Users/you/.cortex/ca/ca.crt ...
```

Restart the program that `agent=` names if it started before `ca_not_before`. When the
line has no `agent=`, restart the `program=` executable. When it has no `program=`,
nothing can name the client after the fact: the connection is gone by the time you
read the log. Restart each agent that started before `ca_not_before`.

**The other one: the client trusts a different CA of the same name.** If the process
started *after* `ca_not_before` and still gets rejected, compare fingerprints —
this is what `ca_fingerprint` is for:

```sh
openssl x509 -in "$NODE_EXTRA_CA_CERTS" -noout -fingerprint -sha256
```

A mismatch against the `ca_fingerprint` in the log means the client is pointed at a
*different* CA file, not a stale one, and restarting it will not help. Every
generated CA is named `CN=authbridge-tls-bridge-ca` and lives at `~/.cortex/ca`, so
nothing but the fingerprint distinguishes them.

This happens whenever `$HOME` differs between the proxy and the client, because
`--local` derives the CA directory from `$HOME`: sandboxes, per-project homes, and
wrappers that set `HOME=$PWD` each get their own CA. Point every environment at one
CA instead:

```sh
cortex serve --local --ca-dir /Users/you/.cortex/ca
```

`--ca-dir` moves only the CA; the config stays at its usual path. On startup the
proxy also warns on its own when a client's recorded CA file is a bridge CA whose
fingerprint differs from the one in force.

**A third cause, once a year: the CA was renewed under you.** The generated CA is
valid for 365 days, and the proxy replaces it about a month before it expires. That
is a new CA, so — exactly as on a first install — every client has to restart to
pick it up. It is the one case nobody expects, because nothing else changed on that
boot. The startup log says so plainly (`tls-bridge: generated self-signed CA`, with
`restart_clients`), and the rejection that follows carries a `ca_not_before` of
minutes ago rather than a year back, so the restart advice is the right advice.

The other reasons you may see, and what each one asks of you:

| Reason | Meaning | Act? |
| --- | --- | --- |
| `passthrough-host` | A host Cortex deliberately does not intercept (GitHub, module proxies, package registries). | no |
| `passthrough-port` | Not a port the bridge watches. | no |
| `passthrough-nontls` | The bytes were not a TLS handshake, so there was nothing to terminate. | no |
| `skip-cached` | An earlier handshake for this host failed, so it is not intercepted for a short window. This applies only to a connection whose program Cortex cannot name — a failed process lookup, or `session.process_attribution: off`; when it can name the program, that program's own record decides instead (`program-refused`). Any failed handshake seeds this, not only a CA rejection — the seeding failure logged its own reason. The window starts at 30s and lengthens only if **rejections** keep coming — a hang-up or a cipher mismatch seeds it but never escalates it; the first client that *does* trust the CA clears it immediately. | find the earlier failure in `proxy.log` and fix that client |
| `program-refused` | An earlier handshake by the program that opened this connection failed, so Cortex did not try to read this one. Only that program is affected: another program talking to the same host is still read. Usually the earlier failure was a CA rejection, but any failed handshake seeds this — the `proxy.log` line for that failure names the program (`program=`, and `agent=` when it runs under one) and logged its own reason. Cortex tries again after a window that starts at 30s and lengthens only if **rejections** keep coming — a hang-up or a cipher mismatch never adds to the count or lengthens the window, and nor does a rejection arriving while the window is still open. After three rejections in a row, each after a window, Cortex stops trying for that program **until Cortex restarts**. A hang-up or a cipher mismatch that is the program's first failure does start the count at one, so a hang-up followed by two such rejections stops it too. A process that started before Cortex's CA (`ca_not_before`) is remembered on its own instead, not as its program: it cannot have loaded that CA, so restarting that process is enough, and a newly started copy of the program is read meanwhile. | find the earlier failure in `proxy.log`; if it was `client-rejected-ca`, restart the client if it started before `ca_not_before`, otherwise point it at the CA, then restart Cortex |
| `os-trust-only` | A Go program on macOS, while macOS does not trust Cortex's CA. Such a program reads no CA file and trusts only the keychain, so showing it Cortex's certificate could only fail; Cortex passes it through from its first connection instead. See [Go tools on macOS](#go-tools-on-macos-are-passed-through-unread). | only if you want it read: trust the CA in your keychain |
| `bridge-disabled` | No TLS bridge is configured. | only if you wanted one |
| `client-hung-up` | The client vanished mid-handshake. Often a cancelled request; not evidence about trust, which is why it carries no advice. OpenCode hangs up rather than rejecting the CA; see [its page](agents/opencode.md#ca-trust). | usually no |
| `handshake-failed` | Some other handshake failure — a version, cipher or ALPN mismatch, or Cortex failing to mint a certificate. | check `error=` in the log |
| `origin-unverified` | **Cortex** could not verify the destination's certificate, so it declined to vouch for it. Bridging would have meant terminating TLS for a server we could not authenticate. Under `fail_closed` the CONNECT is answered `502` `upstream_unverified` instead, and nothing is tunnelled. The first failure for each host logs a WARN (`reason=upstream-verify`). Later failures for that host log at INFO. | investigate the destination |
| `sni-mismatch` | Under `fail_closed`, the client's TLS SNI named a host other than the CONNECT target, so the handshake was refused. The close row carries `421` and `error.kind: misdirected_request`. | check what the client is connecting to |
| `refused-non-tls` | Under `fail_closed`, a connection to a host the bridge intercepts sent bytes that are not a TLS handshake, so it was closed. The close row carries `error.kind: not_tls`. | add the host to `passthrough_hosts` if it should be tunnelled |
| `intercept-refused` | The connection's binding (a driver that owns the connection) refused the CONNECT itself, before any dial. The close row carries the status the binding wrote. | check the driver that owns the connection |
| `binding-opaque` | The connection's binding asked for an opaque tunnel, so the bytes stay unread at the binding's own choice. The TLS bridge was not consulted for this CONNECT. | expected when the binding has no credential for the destination |
| `dial-failed` | Cortex could not reach the destination at all — a DNS failure, a refused connection or a timeout. Without the TLS bridge the CONNECT is answered `502` and no tunnel opened. With the bridge on (this install's default) the CONNECT is answered `200` first, because a redirect can still send the request to a live server; when nothing rescued it, the close row carries that `200` with the dial error in `error`. The TCP dial is bounded at 10s, so a destination that silently drops the SYN (off the VPN that reaches it, a dead NAT) fails within that rather than hanging the agent for longer. | check the destination and the network path to it |

Only a CA rejection asks you to restart anything: `client-rejected-ca` itself, and
`program-refused` when the earlier failure it remembers was one. The others are either
working as intended or point somewhere other than your agents — which is why the reason
is worth reading before acting on it.

`program-refused` and `os-trust-only` are about a program rather than a host, so Cortex
also keeps them as a list, which `cortex doctor` prints and the stats listener serves:

```sh
curl -s http://127.0.0.1:47602/tls-bridge/unread
```

The stats port also serves Go's pprof profiles under `/debug/pprof/` — this answers
"what is the proxy holding in memory", which `ps` RSS cannot (freed pages the kernel
has not reclaimed still count as resident on macOS):

```sh
curl -s --noproxy '*' http://127.0.0.1:47602/debug/pprof/heap -o /tmp/heap.pb.gz
go tool pprof -top -inuse_space /tmp/heap.pb.gz
```

`go tool pprof` cannot read the profile from a pipe, so the two-step form it is. The
`--noproxy '*'` matters on this machine: the shell's proxy env points at cortex itself.
The profiles expose stack traces and argv rather than object contents, but are served
only when `listener.bind_loopback_only` is true (the local install's default), and the
endpoints refuse a non-loopback Host or any browser Origin.

`programs` has one entry per program Cortex is not reading: `program` and `agent` (the
executables), `reason`, `connections` (how many of the program's connections Cortex has
passed through unread since Cortex started), `failures` and `stopped` (on `program-refused`),
and `lastHost`. `pid` appears on an entry kept for one process that started before Cortex's
CA. `hosts` is the host memory behind `skip-cached`: the hosts passed through for clients
whose program cannot be named. On macOS, `osTrustsCA` is whether macOS trusted Cortex's CA
when it last checked.

`naming` appears when something stops Cortex naming its clients' programs, which a sandbox
around the proxy causes. `exe-path-refused` means the proxy may not read other processes'
executable paths, so it can name no client's program: on macOS, allow it with
`(allow process-info-pidinfo (target others))` in the profile the proxy runs under, or, under
nono, `"security": {"process_info_mode": "allow_all"}`. `exe-unreadable` means the proxy can
name a client's program but cannot read the file, so it cannot tell whether it is a Go
program that trusts only macOS. In both cases such a Go program fails its first connection
to each intercepted host instead of being passed through. Cortex logs one warning when it
first happens, and `cortex doctor` shows both.

### Developer tooling is not intercepted at all

`gh`, `go`, `pip` and `npm` work out of the box, without trusting anything. The
bridge ships a default `passthrough_hosts` list — GitHub, the Go module proxy and
checksum DB, the package registries — and tunnels them rather than forging a leaf.

That costs nothing. `inference-parser`, the MCP/A2A parsers and `tool-prune` all act
on agent↔LLM and agent↔tool messages; none of them has anything to say about a
module download. Intercepting those hosts produced no observability and broke every
Go tool, which is the worst of both.

The list is `DefaultPassthroughHosts` in `core/tlsbridge/decision.go`. To pass more
hosts through, such as a GitHub Enterprise server or an internal package mirror whose
tools cannot be told to trust the bridge CA, list them under
`tls_bridge.passthrough_hosts_extra` in `~/.cortex/config.yaml`. They are added to the
default list, which stays as it is:

```yaml
tls_bridge:
  passthrough_hosts_extra:
    - github.example.com
    - "*.registry.example.com"
```

To override the list itself, set `tls_bridge.passthrough_hosts`. An explicit list
**replaces** the default rather than adding to it, and `passthrough_hosts: []`
intercepts everything; `passthrough_hosts_extra` still adds to either, and is still
tunnelled under `fail_closed`, which drops the default list. A change to either key
needs a restart: a reload refuses `tls_bridge.*` edits. Never list an
inference endpoint in either: it would silently stop every plugin on that traffic, with
no error anywhere to notice it by.

### Go tools on macOS are passed through unread

`SSL_CERT_FILE` — the Go one, covering `go`, `gh`, `helm` and `cortex` itself — **does
nothing on macOS**. Go's `crypto/x509` honours it only in `root_unix.go`, which is built
for `linux || freebsd || …` and excludes darwin; on darwin verification is handed to
Security.framework, which consults the keychain alone. No environment variable can change
that.

So on a Mac, Cortex shows a Go program its certificate only when macOS trusts Cortex's
CA. It recognises a Go program from the executable's build information, asks macOS —
reading, never writing — whether it trusts Cortex's CA, and when it does not, passes the
program's HTTPS through unread. The row says `os-trust-only`. The program works exactly
as it does without Cortex, from its first connection; Cortex records the host and the
bytes, as for any tunnel, but not the content.

To have Cortex read those programs too, trust the CA in your login keychain:

```sh
security add-trusted-cert -k ~/Library/Keychains/login.keychain-db \
  -p ssl ~/.cortex/ca/ca.crt
```

Cortex notices within a minute, without a restart. Undo with:

```sh
security delete-certificate -t -c authbridge-tls-bridge-ca \
  ~/Library/Keychains/login.keychain-db
```

`-t` also deletes your trust settings for the CA. Without it, they stay.
[Trusting Cortex's CA](ca-trust.md) tells which other programs the keychain reaches, and
what to know before you trust the CA there.

Trusting the CA does not have every Go program read. One that relays another system's
traffic — `gvproxy`, which carries the podman VM's, whose clients trust their own CAs — or
that trusts a CA list of its own without Cortex's CA in it (`helm --ca-file` naming another
CA, say) is shown Cortex's certificate once macOS trusts it, and refuses it. That
connection fails, and Cortex passes the program through as `program-refused` for a window.

`git`, `curl` and Python are **not** affected on macOS: they read the CA variables on
every platform. (Apple's curl and git, and pip, also read the keychain.) On Linux
`SSL_CERT_FILE` works normally, so a Go program there is read like any other.
`cortex configure claude-code enable` prints a short form of this note on macOS
when it changes your settings (not on a re-run that finds them already enabled).
Setup does not print it. `cortex doctor` lists every program Cortex is passing through
unread, and why, from the proxy's `/tls-bridge/unread` report; on macOS it adds the
command above when Go programs are among them.

### Chromium apps on macOS are passed through unread

Chrome, and the network service of Electron apps such as IBM Bob, Cursor and Slack, trust
only the macOS keychain. No CA variable reaches them. Such an app refuses Cortex's
certificate, and `proxy.log` shows it:

```sh
grep 'client-rejected-ca' ~/.cortex/proxy.log
# ... msg="tls-bridge passthrough" host=api.us-east.bob.ibm.com reason=client-rejected-ca
#     error="remote error: tls: unknown certificate"
#     program="/Applications/IBM Bob.app/Contents/Frameworks/IBM Bob Helper.app/Contents/MacOS/IBM Bob Helper" ...
```

Cortex v0.10.4 and earlier recorded this alert as `handshake-failed` (#2362), so the app
failed again on each call.

After 3 rejections in a row, Cortex stops showing its certificate to that program and
passes it through until Cortex restarts. The row then says `program-refused`. The app works,
but unread.

This affects only the app's network service. An Electron app's extensions run in Node
(for IBM Bob, `IBM Bob Helper (Plugin).app`), which is a different program. Cortex reads it
when it trusts the CA through `NODE_EXTRA_CA_CERTS`.

To have Cortex read the network service too, trust the CA in the keychain, as for
[Go tools](#go-tools-on-macos-are-passed-through-unread), then run
`cortex service restart`. [Trusting Cortex's CA](ca-trust.md) has the details.

## Errors

### `502 Cortex proxy is not serving`

An agent routed through Cortex shows this when the proxy is installed and routed but
not currently serving — a config it cannot load, a crash it is restarting from, or one
of its other ports held by another process (a local install pins them: 47601 for the
session API, 47602 for stats, 47604 for health). The supervisor answers
on the proxy's address while no proxy is running, so that you get this message instead
of a bare connection error that names nothing. Before the first failed start, the body
is:

```
API Error: 502 Cortex is routed in this environment (HTTPS_PROXY) but is not serving. Run: cortex doctor, or run: cortex configure all disable (then restart your agent)
```

(One line; wrapped here only if your terminal is narrow.)

After a start fails, the supervisor finds the cause and puts it in the answer. The reason
phrase becomes one of these:

| Reason phrase | Cause |
|---|---|
| `Cortex cannot start: config error` | The config does not load or is not valid |
| `Cortex cannot start: port in use` | Another process holds one of the proxy's addresses |
| `Cortex cannot start` | The proxy exits at start for another reason. The body gives the last line that the proxy wrote to stderr |

The body names the cause and always ends with the escape command. For a config error:

```
Cortex cannot start: config error in ~/.cortex/config.yaml: <error>. Fix it, or run: cortex configure all disable (then restart your agent)
```

**The one case this cannot cover is a conflict on the forward address itself** — 47600,
or whatever `listener.forward_proxy_addr` names. The supervisor holds that address only
while it is free, so if another process has it, neither the proxy nor this message can
get there and you are back to a bare connection error. `~/.cortex/proxy.log` is where to
look: the proxy says `cannot start: another process already holds this address` on every
start attempt, and names the holder's pid and executable where the kernel will say. Where
it could not, the same line hands you the `lsof` to find it yourself:

```sh
lsof -nP -iTCP:47600 -sTCP:LISTEN
```

Fix the cause that the message names. Run `cortex doctor` for the cause and the escape,
and read `~/.cortex/proxy.log` for what the proxy said as it failed.

#### Route your agents around Cortex

If you cannot fix the cause now, run:

```sh
cortex configure all disable
```

This command unwires every agent that is wired to Cortex (Claude Code, Bob, OpenCode,
Codex and Pi). It records them in `~/.cortex/agents-disabled.json`. It works while
Cortex is down. A session that runs keeps the old proxy setting, so restart each agent
after the command. When Cortex works again, run `cortex configure all enable`. It wires
the recorded agents again and also works while Cortex is down.

#### How Cortex tells you

- The supervisor writes the cause to `~/.cortex/proxy-down.txt`. It removes the file when
  the proxy runs healthy for 10 seconds, or when the supervisor stops. `cortex doctor`
  prints the cause from this file, with the escape command.
- After 60 seconds with no healthy run, the supervisor sends an OS notification. It sends
  it again every 15 minutes while Cortex stays down. It sends none while
  `~/.cortex/agents-disabled.json` exists. `cortex configure <agent> enable` removes
  that agent from the file when it leaves the agent fully wired. The file goes with its
  last agent.
- On macOS the notification comes from `osascript`, so it shows as Script Editor. To keep
  it on screen, set System Settings > Notifications > Script Editor to Alerts. On Linux
  the notification comes from `notify-send`.

No single response field reaches every client, so the response sets two: the reason
phrase and the body above. What you actually see
depends on which client you are reading this from:

| Client | What it shows |
|---|---|
| `curl` 8.7.1 | `curl: (56) CONNECT tunnel failed, response 502` — neither the reason phrase nor the body |
| Go `net/http` | the reason phrase, as the error text |
| Claude Code | the body, inside its own `API Error: 502 ...` framing |

Two things to expect, neither of them fast. Requests **fail** rather than going out
unobserved, which is deliberate: Cortex does not let traffic past unseen just because
it is down — failing closed buys legibility, not speed. And the message is not
prompt: against Claude Code it took three retries and over two minutes before this
surfaced, so allow a couple of minutes before concluding the fix did not work.

This does **not** appear after `cortex service stop`, which stops the supervisor
too — nothing is left to answer on the address, so a stopped Cortex still looks like
a bare connection error, and `stop` already tells you how many connections it cut.
`cortex service stop` and `cortex service uninstall` also list the agents that are wired
to Cortex, and print `cortex configure all disable`.

The supervisor reads the address once, at its own start. If you edit
`listener.forward_proxy_addr`, restart the service rather than only the proxy — the same
rule every other `listener.*` field follows.

The supervisor runs on macOS and on Linux. The launchd plist and the systemd unit both
run `cortex serve --supervise`.

### A request gets `421 Misdirected Request`

Inside a bridged tunnel, every decrypted request must name the tunnel's own destination
in its `Host` header — same host, compared without case or a trailing dot, and the same
port, `443` when none is given. One that names another host or port is refused with a
421 before any plugin runs and is never sent anywhere, because the proxy would dial the
CONNECT target while every host-based policy judged the `Host` header. The timeline shows
it as a 421 with `error.kind: "misdirected_request"` under the CONNECT target's host. A
plaintext proxied request has no such gap: its destination is the request line's, and
the `Host` header is ignored.

### Failing closed

By default the bridge falls open: a connection it cannot read is tunnelled, so the
agent's call still works. `tls_bridge.fail_closed: true` instead bridges or refuses
every connection the bridge intercepts, so policy judged on a host covers every byte
sent to it:

- An origin that fails verification is refused on the CONNECT: `502`
  `upstream_unverified`, with `X-Cortex-Egress-Error: upstream_unverified` and a
  JSON body. The check is a `HEAD` bounded at 10s,
  so a timeout or reset is refused the same way; `error.message` says which. An
  origin that could not be dialled still gets a `200`, and each request is verified
  when sent.
- An SNI that names another host than the CONNECT target is refused (`sni-mismatch`,
  `421`). The comparison is textual, so CONNECT by name, not IP.
- A client that rejects Cortex's CA is refused every time, and nothing is
  remembered. Go tools on macOS need the CA in the keychain.
- Bytes that are not a TLS handshake are refused (`refused-non-tls`).

The default `passthrough_hosts` list is dropped; an explicit list, and every host in
`passthrough_hosts_extra`, is still tunnelled. `listener.skip_hosts` destinations are
verified too, so give a private-CA origin `upstream_ca_bundle`. `fail_closed` cannot be
combined with `upstream_insecure`.

On the transparent listener, `passthrough_hosts` is judged by the dialled address,
so only IP entries apply. The sniffed SNI is the host, so `sni-mismatch` fires only
when the SNI could not be sniffed, such as a ClientHello over 8 KiB. Refusals there
are close rows, since there is no CONNECT to answer.

## Problems with one agent

- [Claude Code](agents/claude-code.md#known-issues)
- [Codex](agents/codex.md#known-issues)
- [OpenCode](agents/opencode.md#known-issues)
- [Pi](agents/pi.md#known-issues)
- [IBM Bob](agents/bob.md#what-it-knows-and-what-it-does-not)
- [Any other agent](agents/any-agent.md)
