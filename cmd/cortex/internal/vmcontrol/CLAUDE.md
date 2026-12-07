# cmd/cortex/internal/vmcontrol — agent notes

Loaded by Claude Code when you read a file in this directory. The repo-wide rules are in the root [`CLAUDE.md`](../../../../CLAUDE.md).

## MOCA SBX VM control channel

For MOCA SBX deployments (#1477): SBX microVMs have **no network**. Each VM's
egress lands on its **own host Unix socket**, bound by MOCA's `vmpool` (the only
process that knows the jail layout) and handed to the Cortex forward proxy at
run time over a control socket as SCM_RIGHTS. **The descriptor is the
identity**: which listener accepted a connection says which VM is calling, and
VMs come and go every few seconds, so listeners appear and disappear without a
restart.

**Only the `hostegress` build links it.** `cmd/cortex`'s driver files carry
`include_driver_moca`, which only the `hostegress` profile emits. Every other
build, laptop and sidecar alike, compiles `cmd/cortex/vmcontrol_off.go` instead
and ignores the variables below. To run `cmd/cortex`'s driver tests:
`go test -tags "$(go -C ../../scripts/profile-tags run . hostegress)" ./...`
from `cmd/cortex`. With `MOCA_EGRESS_CONTROL_SOCK`, `MOCA_EGRESS_CONTROL_UIDS`
and `MOCA_EGRESS_ALLOW` set, that build needs no `--config`: it starts from
`cmd/cortex/hostegress.yaml` (see
[`cmd/README.md`](../../../../cmd/README.md#configuration)). It warns at startup
naming each `MOCA_EGRESS_` variable it finds set but does not read.

**Environment (env-only for now — the conformance harness's channel; operator
YAML follows when there is an operator to configure it):**

| Variable | Meaning |
|---|---|
| `MOCA_EGRESS_CONTROL_SOCK` | The control socket path. Unset/empty = the channel is **off**, and today's behavior is unchanged byte for byte. |
| `MOCA_EGRESS_CONTROL_UIDS` | Comma-separated uids allowed to connect to the control socket (peer-credential gate). Required when the socket is set — a control socket that admits nobody is a misconfiguration, and one that admits everybody would be worse. |
| `MOCA_TENANCY` | `unset`/`single` = this slice; `multi` = **boot failure** naming the variable (single-tenant only, MI1 S2). Checked only when the socket is set. |
| `MOCA_EGRESS_MAX_CONNS_PER_VM` | Concurrent connections per VM (default 32). Positive integer; anything else is a boot failure naming the variable. |
| `MOCA_EGRESS_MAX_REQUESTS_PER_SESSION` | Requests per session, summed across its VMs (default 10000). Same parsing. |
| `MOCA_EGRESS_ALLOW` | Comma-separated egress allow list in moca's grammar (`allow.go`, `ParseAllow`). Required when the socket is set. See "The allow list" below. `listener.egress_allow_hosts` wins when both are set, and keeps its strict `host:port` grammar. |
| `MOCA_EGRESS_IDLE_TIMEOUT_S` | Idle time of a VM connection, in seconds (default 300). Positive integer; zero and anything else are a boot failure naming the variable. |
| `MOCA_EGRESS_RESPONSE_HEADER_TIMEOUT_S` | Time to wait for the upstream's response headers, in seconds (default: the idle value). Same parsing. A time-out is `502 upstream_unreachable`. Applies to the forward-proxy transport and to the TLS bridge's re-origination client, so bridged upstreams are bounded the same. |
| `MOCA_EGRESS_RESOLVER` | `host:port` of the DNS server that the egress guard asks. Unset = `net.DefaultResolver`. |
| `MOCA_EGRESS_PERMIT_CIDRS` | Comma-separated CIDRs added to the egress guard's permit list. A bad item is a boot failure; the error never prints a value. |
| `MOCA_EGRESS_CREDENTIALS_URL` | The credential control plane's URL (#2088). Must be `https` (or `http` with a `127.0.0.1` host) and carry no path, query, fragment or userinfo. Unset = credentials are off and every CONNECT stays an opaque tunnel. When it is unset, any of the seven variables below set is a boot failure (`<NAME> is set but MOCA_EGRESS_CREDENTIALS_URL is not`). |
| `MOCA_EGRESS_CREDENTIALS_TOKEN_FILE`, `MOCA_EGRESS_CREDENTIALS_CA`, `MOCA_EGRESS_CREDENTIALS_TIMEOUT`, `MOCA_EGRESS_NONE_TTL_S` | The bearer-token file (read once at construction), the API CA, the lookup timeout (default 3 s) and the not-found TTL (default 60 s, clamped to 5-300 s). `MOCA_EGRESS_CREDENTIALS_CA` REPLACES the system roots for the control-plane client only. File defaults under `CREDENTIALS_DIRECTORY`: `egress-token`, and `egress-api-ca.crt` only when that file exists. |
| `MOCA_EGRESS_CA_CERT_FILE`, `MOCA_EGRESS_CA_KEY_FILE`, `MOCA_EGRESS_UPSTREAM_CA` | The leaf-signing CA pair that mints the leaf the guest trusts; required with the URL, and a boot failure when unusable. File defaults under `CREDENTIALS_DIRECTORY`: `egress-ca.crt` and `egress-ca.key`. `MOCA_EGRESS_UPSTREAM_CA` ADDS roots for upstream certificate checks — not the same as `MOCA_EGRESS_CREDENTIALS_CA`, which replaces them. |

With the socket set, the driver gives settings to the egress guard (a 10 s dial
timeout, the resolver, the permit CIDRs). Thus it requires
`listener.egress_guard.enabled`; with the guard off, startup fails. With the
guard on, the plain-HTTP dial, the CONNECT dial and the TLS bridge's upstream
all resolve through the guard, so the resolver covers each of them.

**The allow list** (`MOCA_EGRESS_ALLOW`): entries are `host[:port]`. An entry
with no port means 443 for CONNECT and 80 for plain HTTP. `*.suffix` matches
strict subdomains only: `*.example.com` matches neither `example.com` nor
`badexample.com`. Hosts are compared in lower case with no trailing dot. `*`
alone is allow-all: no allow list and no private-range check. Link-local,
the metadata addresses `169.254.169.254`, `fd00:ec2::254`, `100.100.100.200`
and `168.63.129.16`, multicast, unspecified and `255.255.255.255` stay
refused. `*` with other entries is a boot failure.

Every refusal on a connection the driver hands over is in moca's format:
`vmBinding.Refusal` turns the forward proxy's refusal into status,
`X-Moca-Egress-Error: <code>`, `text/plain` body `<code>: <host>`.

**The control protocol** (`vmcontrol`): 4-byte big-endian length + protobuf,
≤64 KiB frames; `ControlRequest{Register{vm_id, sid, grant} | Unregister{vm_id}}`
(oneof; field 3 reserved for S2's Rebind — the decoder skips unknown fields),
`ControlReply{ok, code, message}`; refusal codes `bad_request`,
`duplicate_vm`, `handler_error`. A Register's fd rides as SCM_RIGHTS on the
sendmsg carrying the frame's first byte. The protobuf codec is hand-rolled
(moca's `gen/go` module is unpublished, so it cannot be imported) and pinned by
golden tests against bytes generated by moca's own `proto.Marshal`. The whole
package is ported from moca's `remote-worker/internal/egress/control` (also
internal, also unimportable) — Unix-only (`SCM_RIGHTS`, `SO_PEERCRED` on
Linux / `LOCAL_PEERCRED` on darwin, fail-closed on other unixes).

**Semantics worth knowing:**

- One `forwardproxy.Server` — one pipeline, one session store — serves every
  VM listener. Identity flows through one `pipeline.Binding` (see
  [framework-architecture §8b](../../../../docs/framework-architecture.md#8b-connection-identity-binding-and-caller)).
  The driver's `vmBinding` implements it. `vmBinding.ServeHTTP` attaches it
  to each request with `pipeline.WithBinding`. The forward proxy calls
  `Admit` once for each plain request, CONNECT and decrypted request. `Admit`
  strips `X-Moca-*`, `Proxy-Authorization` and the session-id headers
  (`guestStrippedHeaders`) from the guest request, charges the request cap,
  and returns `Caller{SessionID: sid}`. It also strips the guest's `Proxy-*`
  headers and the headers that its `Connection` header names — except the
  WebSocket upgrade pair, which must reach the origin for a handshake to be
  forwarded (`forwardproxy.UpgradesToWebSocket`). Other guest headers,
  `Authorization` and `User-Agent` among them, are not stripped. **This is a
  deliberate divergence from moca**, which strips `Upgrade` in both directions
  and answers the origin's 101 with `502 upstream_unreachable`: cortex
  forwards VM WebSockets on purpose. Do not "fix" it back in a parity pass.
  After the request cap is charged, a request that is not HTTP/1.1 gets
  `400 bad_request`. `vmBinding.Response` strips the upstream's `Proxy-*`,
  `X-Moca-*` and `Connection`-named headers before the guest sees them (an
  upgrade-shaped answer keeps its `Upgrade` for the same handshake reason).
  The driver sets `forwardproxy.Server.RequireBinding`, so a request with no
  binding gets `403 no_binding` and nothing is dialed. The `Caller`'s session
  **wins over every header- and process-derived id** and is recorded as
  `SessionSourceConnection`. Thus a guest cannot file its VM's traffic under a
  session that it only names. The driver sets no `Caller.Subject`, so
  `pctx.Identity` stays nil on moca connections.
  **The rule covers refusals, not only requests that reach the pipeline**: a
  request turned away *before* hydration — an off-list egress destination on
  either the plain or CONNECT path, a body too large to buffer, a bridged
  request whose `Host` is not its tunnel's — records a row too. The proxy
  admits each request once, stores the `Caller` in the request context, and
  reads its session (`callerSessionID`) at every pre-pipeline recording site, with attribution pinned
  empty there as hydration does it, so no VM's row is filed by
  header/process/`ActiveSession()` or stamped with the host process that owns
  the control socket.
  **It also survives `session.enabled: false`**: the `Caller`'s session needs no store
  (`sessionViewFor` falls back to an ID-only view), so turning the store off
  stops recording without un-identifying the VMs.
- A Register carrying a non-empty **grant** is refused with `bad_request`
  (single-tenant slice); tenancy is decided once at boot by `MOCA_TENANCY`.
- **Unregister closes the listener and every live connection — hijacked
  CONNECT tunnels included**, which `http.Server.Close()` alone would leave
  open (hence `trackedListener`/`trackedConn`), and returns only after each
  in-flight request's wrapper has emitted its terminal audit line.
- **Bindings are keyed by (control connection, `vm_id`)** (`ConnKey`). Two
  control connections can hold the same `vm_id`, and neither cuts the other
  off. `Unregister{vm_id}` and the close of a connection (`dropConn`) remove
  only the bindings of that connection. Thus a vmpool crash or restart
  unbinds its own VMs, and a redialled vmpool's new Register adds a binding
  next to the stale one until the old connection closes. The same `vm_id`
  twice on one connection is `duplicate_vm`. A Register with an empty `sid`
  is `bad_request`.
- **Audit seed** (#1477 scope; #1482 completes it): one terminal JSON line per
  request on stdout, in moca's `Event` shape (`vm_id`, `sid`, `host`,
  `method`, `path`, `status`, `decision` of `tunnel`/`forward`/`aborted`/
  `conn_cap`/`request_cap`, `via: "moca-egress"`). `host` has no port, is
  lower case and has no trailing dot. When the answer carries
  `X-Moca-Egress-Error`, its code is the `decision` (for example
  `bad_request`, `destination_denied`). `vmBinding.Response` removes that
  header from upstream answers, so only the proxy's own refusals set it. `sub`, `dial_addr`, `credential`, byte counts and the
  journald/async seam are #1482's. A request that arrives inside the
  **aborted window** — after Unregister set the flag, before it closed the
  conns — is answered `503` with `Connection: close` and emits its own
  `aborted` line, rather than returning silently and letting `net/http` send
  an empty `200` the guest would read as success. A request whose line is
  already out (a refusal, or its `Record`) gets no `aborted` line beside it,
  even when Unregister lands before its handler returns.
- **A temporary accept error on the control socket is retried**, 5ms doubling
  to 1s, as `net/http`'s own accept loop does. Only a permanent error comes
  back from `Serve` — and it must, because `startVMControl` hands that to
  `fatalf`: an `EMFILE` on a proxy holding a listener per VM plus their
  tunnels would otherwise exit the process and take every VM's egress with it.
  Each per-VM `http.Server` also carries bootstrap's `ReadHeaderTimeout`
  (10s), so a guest cannot hold a conn slot by dripping headers.
- **Idle timeout** (`Limits.IdleTimeout`, default 300 s): every `Read` and
  `Write` on a VM connection resets a timer on its `trackedConn`, and the
  timer closes the connection. Every byte on either leg passes through the
  guest conn, so one timer bounds plain requests, bridged tunnels and opaque
  CONNECT tunnels. A tunnel that moves bytes stays open. The per-VM
  `http.Server.IdleTimeout` is the same value. The driver does not set the
  forward proxy's `BridgedIdleTimeout`.
- **Caps** (`Limits`; names and defaults follow moca-egress, the mechanics are
  ours):
  - **Per-VM connections** are counted in `trackedListener`. One past the cap
    is answered `429 conn_cap: <vm>` at accept, before any byte is read, off
    the accept loop. At most 8 answers per VM are in flight; past that the
    conn is closed unanswered, and Unregister closes those in flight. The
    audit event is written by an answer goroutine once its conn is closed, so
    a slow sink holds answer slots and never the accept loop or Unregister; a
    conn_cap line can follow Unregister. One event stands for the refusals
    in the second after it (`coalesced`), moca-egress's per-second
    coalescing. While every answer slot is held, none reports,
    so the next event carries more. An admission resets the window, and
    refusals after a burst's last event are reported with the next one.
    The suite checks only that an event arrives.
  - **Per-session requests** are one shared counter per sid, separate from
    the session-budget plugin, which counts inference calls. Every plain
    request, CONNECT and bridged (decrypted) request counts, the last through
    `Admit`, which can refuse. Past the cap: `429 request_cap:
    <host>` (a bridged refusal names the tunnel's host), `Connection: close`,
    nothing upstream. The refusal records no session-store row; its audit
    event is the record. A refused over-cap request writes one `request_cap`
    line, and no second terminal line (`statusWriter.lined`). The count is
    per session, not per control connection: two connections that register
    VMs of one session share one count. The count lives while the session has a VM and for
    an hour after its last one unregisters (moca's `sessionIdle`), so a
    vmpool redial continues it. Register sweeps expired counts at most once a
    minute; tests drive `Registry.now`.
- Local test runs: the macOS seatbelt sandbox refuses `AF_UNIX` binds, so
  `server_test.go` skips there (CI's Linux runners run it); the registry and
  wire tests run everywhere, with the registry tests driving the real
  forwardproxy handler over TCP listeners standing in for the handed-over
  Unix ones.
