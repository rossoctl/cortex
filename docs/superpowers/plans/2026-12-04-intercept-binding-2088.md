# Per-caller interception (Binding.Intercept) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A shared egress proxy adds each caller's own credential for a destination and opens TLS only where that caller has one: a `Binding.Intercept` seam in the core, moca's credential client, cache and injection rules in the moca driver.

**Architecture:** The core gets only seam methods (`Binding.Intercept`, `Tunnel`, `TunnelTLS`) plus the fixed rules for a tunnel a binding asked for (both TLS handshakes, one upstream connection, `Outbound` before the send). The credential client, its cache, the choice to intercept, the injection rules and the per-connection revocation state live in the moca driver (`core/listener/vmcontrol`, behind `include_driver_moca`). Requests without a binding see no change.

**Tech Stack:** Go 1.26, `crypto/tls`, existing `core/tlsbridge` (Minter, Terminator), existing `forwardproxy.Server`.

**Spec:** GitHub issue rossoctl/cortex#2088 (quoted in full in this plan's context; the issue text is the spec — read it with `gh issue view 2088 --repo rossoctl/cortex` before starting a task). Base: `0c72588100a226c81b92a49fe753cfde22ab1bf6` (issue line numbers were taken at `b545a7063`; find every place by name, not by line number).

## Global Constraints

- The core (`core/listener/forwardproxy`, `core/pipeline`, `core/tlsbridge`) gets no moca identifier and no branch that asks whether a request is bound beyond calling the seam. All moca behavior goes into `core/listener/vmcontrol`.
- Every existing call to `tlsbridge.Terminate` and to the Minter from the laptop/sidecar paths stays byte-for-byte the same in behavior. `TestMint_WarnsWhenIssuerIsExpiring` and `bridgedopen_test.go` pass unchanged.
- Requests without a binding keep `tls_bridge`'s rules unchanged, including a CONNECT with no binding: classification, skip/program sets, fail-closed verify, opaque fallback.
- A `Tunnel` connection never falls back to an opaque tunnel, whatever `tls_bridge.fail_closed` says. Any failure on either leg ends the connection.
- No credential value (header value, credential name, subject) appears in a log line, an error string or a metric.
- Refusals on a driver connection are in moca's shape (`vmBinding.Refusal`: status, `X-Moca-Egress-Error: <code>`, body `<code>: <host>`).
- Sign off every commit (`git commit -s`); end commit messages and PR bodies with `Assisted-By: Claude (Anthropic AI) <noreply@anthropic.com>`. PR title prefix `feat:`.
- Log with `log/slog`. Tests wait on events, not on the clock.
- The `Tunnel.Outbound` `note` return value: the core does not read it in this issue. Drop it silently at the call site; #2089 wires it into `Outcome`. Write a one-line comment at the drop site naming #2089.

## Review Focus

Five failure modes the task tests do not all pin; each owning task adds a test:

1. A bound CONNECT whose binding returns a nil Tunnel must not consult `tls_bridge` at all — a host `tls_bridge` would intercept stays opaque (T3 test).
2. A `Tunnel` whose upstream handshake fails must answer `502 upstream_unverified` BEFORE the guest gets `200`, with `fail_closed` off (T3 test).
3. A plugin or recorder must never see a header `Outbound` set (T4 test: a recording plugin runs and asserts the header is absent from its view).
4. All decrypted requests of one guest connection must ride ONE upstream connection (T4 test: two requests, server counts connections == 1).
5. A credential reply that breaks a hardening rule (bad header name, CR in value, port 0) is an error and is NOT cached — a retry re-lookups (T2 test).

---

## PRs

| PR | Title | Parent | Tasks | estLines |
|---|---|---|---|---|
| P1 | `feat: Tunnel seam on Binding.Intercept in the forward proxy` | (none) | T1, T2, T3 | ~1100 |
| P2 | `feat: Moca credential client and per-caller interception in the moca driver` | P1 | T4, T5, T6, T7, T8 | ~1900 |

P2 stacks on P1: the driver's `Intercept` implements the seam T2 adds. Each PR passes the gate alone on top of its parent.

---

### Task T1: tlsbridge termination and minting options

**Depends on:** (none)

**Files:**
- Modify: `core/tlsbridge/terminator.go`
- Modify: `core/tlsbridge/minter.go` (MinterOpts only)
- Test: `core/tlsbridge/terminator_test.go`, `core/tlsbridge/minter_test.go`

**Interfaces:**
- Produces:
  - `func TerminateGuest(client net.Conn, host string, o GuestTLSOptions) (*tls.Conn, error)` in `terminator.go`, with
    `type GuestTLSOptions struct { Certificate func(host string) (*tls.Certificate, error); NextProtos []string; MinVersion uint16 }`.
    SNI rule: a non-empty SNI that does not `sameHost`-match `host` fails with `ErrSNIMismatch`; an empty SNI is allowed only when `host` is an IP literal (`net.ParseIP(hostOnly(host)) != nil`), else it fails with `ErrSNIMismatch`. Handshake bounded by the existing `handshakeTimeout`; deadline cleared on success. Existing `Terminate` keeps its signature and behavior and may share a private helper.
  - `MinterOpts.ClampNotAfter bool` — when true, `mint` clamps the leaf's `NotAfter` to the issuer CA's `NotAfter`.
  - `MinterOpts.RefuseInvalidIssuer bool` — when true, minting with an issuer CA that is not valid now (`time.Now()` outside `[NotBefore, NotAfter]`) returns an error; it does not log a warning instead.

**Steps:** add the failing tests (SNI-mismatch for a name, empty SNI accepted for an IP literal and refused for a name, MinVersion honored, clamp and refuse-invalid-issuer cases; a leaf whose CA expired yesterday errors under `RefuseInvalidIssuer`), run `GOWORK=off go test ./tlsbridge/...` from `core/` to see them fail, implement, re-run to pass, run `TestMint_WarnsWhenIssuerIsExpiring` unchanged, `gofmt -l core/tlsbridge`, commit `feat: add guest-termination and minter options for bound tunnels`.

### Task T2: the seam — Binding.Intercept, Tunnel, TunnelTLS, and the CONNECT path

**Depends on:** T1 (tunnelServe calls `tlsbridge.TerminateGuest` and passes `GuestTLSOptions` this task adds)

**Files:**
- Modify: `core/pipeline/caller.go`
- Modify: `core/listener/forwardproxy/tunnel.go`
- Test: `core/listener/forwardproxy/intercept_test.go` (new)

**Interfaces:**
- Produces (exact, in `core/pipeline/caller.go`; names from the issue):

```go
// Intercept decides an admitted CONNECT, after the allowlist and the address
// check and before the dial. dialAddr is the checked address.
//   (nil, true):  an opaque tunnel. The core's own interception rules
//                 (tls_bridge) are not consulted for this CONNECT.
//   (t, true):    intercept, with t.
//   (_, false):   Intercept has answered w. Nothing is dialed.
Intercept(w http.ResponseWriter, r *http.Request, host string, port int, dialAddr string) (Tunnel, bool)

type Tunnel interface {
    TLS() TunnelTLS
    // Outbound runs on each decrypted request after the outbound pipeline, as
    // the last step before the upstream send. ok false = it has answered w.
    Outbound(w http.ResponseWriter, r *http.Request) (note any, ok bool)
}

type TunnelTLS struct {
    Certificate func(host string) (*tls.Certificate, error)
    NextProtos  []string
    RootCAs     *x509.CertPool
    MinVersion  uint16
}
```

  `Tunnel` is added to the `Binding` interface. Every in-tree implementer outside tests is `vmBinding` (PR P2) — in P1, update the test bindings in `core/listener/forwardproxy/binding_test.go` and any other compile-site with a no-op `Intercept` returning `(nil, true)`. `GOWORK=off go build ./...` in `core/` and `cmd/cortex` finds them all.

- In `handleConnect` (`tunnel.go`): after `pctx.DialedAddr` is set and before `dialUpstream`, if a binding is present (`pipeline.BindingFrom(r.Context())`), call `b.Intercept(w, r, hostOnly(r.Host), portOf(r.Host), dialTarget)`. On `ok == false`: record the refusal like the egress-guard refusal does (`refuseConnect` shape through the binding's `Refusal`), return; nothing is dialed. On a nil Tunnel: continue to the opaque tunnel path, but skip every `tls_bridge` decision for this CONNECT (`bridgeable` reports false for it, `s.TLSBridge` is never consulted — including the sniff block: a bound nil-Tunnel CONNECT gets its 200 and the plain copy tunnel, no peek). On a Tunnel `t`: run the new `tunnelServe` below instead of the rest of `handleConnect`.

- `tunnelServe(w, r, pctx, tl, t Tunnel, dialTarget string)` in `tunnel.go`, the core's fixed rules:
  1. Hijack check as today. Dial `dialTarget` with `connectDialTimeout` (reuse `s.dialUpstream` with `bridgeable=false`, no parent — a bound CONNECT goes direct).
  2. TLS-handshake the upstream on that connection with `t.TLS().RootCAs`, `NextProtos`, `MinVersion`, SNI = the CONNECT host — BEFORE the guest gets 200. No request is sent to verify. On failure: `refuse(w, r, pipeline.DenyStatus(http.StatusBadGateway, pipeline.ErrorKindUpstreamUnverified, "upstream certificate did not verify"), nil)`, `tl.open(pipeline.TunnelOriginUnverified)`, `tl.close(...)`, return.
  3. Hijack, write the 200 (same bytes as today), keepalive both conns, replay peeked bytes as today.
  4. Terminate the guest with `tlsbridge.TerminateGuest(clientConn, hostOnly(r.Host), GuestTLSOptions{Certificate: t.TLS().Certificate, NextProtos: t.TLS().NextProtos, MinVersion: t.TLS().MinVersion})`. `ErrSNIMismatch` or any handshake failure, or a first byte that is not a TLS ClientHello (peek 5 bytes as the sniff block does): close both conns, record `tl` open/close with the reason, return. No opaque fallback, no skip-set writes, no `bridgeMemory`.
  5. Serve the decrypted connection with `tlsbridge.ServeConnIdle` and a handler like `bridgedHandler`: re-attach the CONNECT's binding (`tl.binding`), set `r.URL.Scheme/Host`, and additionally store the Tunnel for T3 via a new unexported context key `tunnelKey{}` (`withTunnel(ctx, t)` / `tunnelFrom(ctx)`), then `s.serveOutbound(w, r, tl)`.
  6. `s.TLSBridge` may be nil on this whole path; nothing here dereferences it.
  7. The one handshaked upstream connection is handed to T3's serveOutbound through the same context (`withTunnel` carries the Tunnel; T3 adds the connection). Until T3, store the upstream `*tls.Conn` on the tunnel context too and close it when `ServeConnIdle` returns; `tl.finish()` as `bridgeServe` does.

**Steps:** write `intercept_test.go` with a fake binding over a real TLS upstream: nil Tunnel stays opaque even for an interceptable host; ok=false answers and dials nothing (upstream listener sees no connection); a Tunnel gets its 200 only after the upstream handshake (assert ordering with a blocking listener); a bad upstream cert answers 502 with `fail_closed` off; an SNI for another host and a non-TLS first byte close without an opaque tunnel. Run to fail, implement, run to pass, then the whole `core/listener/forwardproxy` package and `TestMint_WarnsWhenIssuerIsExpiring` / `bridgedopen_test.go` unchanged. Commit `feat: Binding.Intercept seam and core tunnel rules`.

### Task T3: serveOutbound — one upstream connection and the Outbound hook

**Depends on:** T2 (consumes `withTunnel`/`tunnelFrom` and the handshaked upstream conn T2 stores; changes the same `tunnel.go`/`server.go` code paths)

**Files:**
- Modify: `core/listener/forwardproxy/server.go` (the client-choice block at `client := s.Client`, about line 873) and `tunnel.go`/`bridging.go` as the context plumbing needs
- Test: `core/listener/forwardproxy/intercept_test.go`

**Interfaces:**
- Consumes: `withTunnel`/`tunnelFrom` from T2, the handshaked upstream conn.
- Produces: behavior later tasks rely on — every decrypted request of one Tunnel rides that Tunnel's own upstream connection, and `Tunnel.Outbound` runs as the last step before `client.Do(r)`, after the outbound pipeline and after every plugin and recorder.

- Build the per-Tunnel upstream `*http.Client` once in `tunnelServe`: an `&http.Client{Transport: &http.Transport{...}}` whose `DialTLSContext`/`DialContext` returns the one handshaked `*tls.Conn` the first time and errors after the connection is gone (HTTP/1.1 keep-alive reuses it; `MaxConnsPerHost: 1`, `ForceAttemptHTTP2: false`). Set its `ResponseHeaderTimeout` from `s.TLSBridgeUpstreamHeaderTimeout`-equivalent — reuse whatever the bridge's re-origination client uses today; if that lives on `s.TLSBridge`, use the server's existing default (`s` has the moca response-header setting on the forward proxy transport — read `Server` fields, do not dereference `s.TLSBridge`).
- Store that client next to the Tunnel in `tunnelFrom(ctx)`. In `serveOutbound`, when a tunnel is present: use its client instead of `s.Client`/`s.TLSBridge.Upstream`, and immediately before the send (after `stampAttribution`, before `client.Do(r)`) call `t.Outbound(w, r)`; on `ok == false` return without sending (the note return value is dropped — one-line comment naming #2089).
- An upstream `Refusal` from the egress guard etc. keeps today's handling.

**Steps:** failing tests first — two decrypted requests on one Tunnel, upstream test server counts TCP/TLS connections == 1; a fake plugin that records the headers it saw asserts the header `Outbound` sets is absent from the plugin's and the recorder's view (run with a recording listener); `Outbound` returning false sends nothing upstream (server sees no request) and answers the guest. Implement, re-run, whole package, commit `feat: per-tunnel upstream connection and Outbound hook`.

### Task T4 (PR P2): moca credential settings and client

**Depends on:** (none)

**Files:**
- Create: `core/listener/vmcontrol/cpcreds.go`
- Modify: `cmd/cortex/vmcontrol.go` (env parsing), `cmd/cortex/vmcontrol_test.go`
- Test: `core/listener/vmcontrol/cpcreds_test.go` (fake control plane over `httptest`)

**Interfaces:**
- Consumes: nothing from T1-T3 (pure driver code).
- Produces (used by T5, T6):

```go
type CredentialSettings struct {
    URL        string        // MOCA_EGRESS_CREDENTIALS_URL; empty = credentials off
    TokenFile  string        // MOCA_EGRESS_CREDENTIALS_TOKEN_FILE
    CA         string        // MOCA_EGRESS_CREDENTIALS_CA — REPLACES the system roots
    Timeout    time.Duration // MOCA_EGRESS_CREDENTIALS_TIMEOUT, default 3s
    NoneTTL    time.Duration // MOCA_EGRESS_NONE_TTL_S, default 60s, clamp 5-300s
}
type Credential struct {
    Name       string
    Port       int      // 1-65535
    PathPrefix string   // moca's grammar: "" or "/" or "/a/b"
    Headers    []Header // 1-4
    ExpiresAt  time.Time
    Subject    string
}
type Header struct{ Name, Value string }
// Lookup returns the credentials for (session, host), or a typed error.
// A 404 body {"code":"no_credential"|"sandbox_not_found","ttlSeconds":n}
// is a typed not-found, not an error.
func (c *CredClient) Lookup(ctx context.Context, session, host string) ([]Credential, time.Duration, error)
```

- Endpoint: `POST <URL>/v1/egress/credential`, body `{"sandbox": <session>, "host": <host>}`, `Authorization: Bearer <contents of TokenFile>` (read once at construction; a read failure is a construction error). Reply `{"subject", "ttlSeconds", "credentials": [{"name","port","pathPrefix","headers":[{"name","value"}],"expiresAt"}]}`, `expiresAt` RFC 3339. The subject is kept with each credential.
- `404` handling: body code `no_credential` cached for `NoneTTL` (a `ttlSeconds` in the reply wins, still clamped 5-300 s), `sandbox_not_found` cached 5 s (reply `ttlSeconds` wins too); a 404 with any other code is an error.
- Client hardening — a reply that breaks a rule is an error and is never cached: HTTPS only (HTTP only for a `127.0.0.1` host), TLS 1.2 minimum, 3 s default timeout, no redirects, no proxy (`CheckRedirect` errors, `Proxy: nil`), 1 MiB reply limit (`io.LimitReader` and reject on overflow), URL must have no path/query/fragment/userinfo. Per credential: 1-4 headers, name 1-64 chars of `[A-Za-z0-9-]`, no case-insensitive duplicates, no `proxy-*` or `x-moca-*` prefix, not in moca's refused set (`Connection`, `Content-Length`, `Host`, `Transfer-Encoding`, `Te`, `Trailer`, `Upgrade` — moca's set; use this list), value with CR/LF/NUL refused, `port` 1-65535, `pathPrefix` either empty, `/`, or `/` followed by segments of `[A-Za-z0-9._-]` separated by `/` with no trailing `/` and no `//`.
- `MOCA_EGRESS_CREDENTIALS_CA` replaces the system roots for this client only. moca's CA settings (`MOCA_EGRESS_CA_CERT_FILE`/`_KEY_FILE`, default `$CREDENTIALS_DIRECTORY/egress-ca.crt`/`egress-ca.key`), `MOCA_EGRESS_UPSTREAM_CA` (added to the system roots for upstream checks), the token default `$CREDENTIALS_DIRECTORY/egress-token`, and `egress-api-ca.crt` only when that file exists, are parsed in `cmd/cortex/vmcontrol.go`: when `CREDENTIALS_DIRECTORY` is set and the explicit variable is not, use the file default. Keep today's boot failure for credential settings without `MOCA_EGRESS_CREDENTIALS_URL`; with the URL set, all are read and no longer warned.
- Add the settings struct to what `cmd/cortex` passes into the vmcontrol driver's construction path (extend the existing driver config; the wiring point is where `MOCA_EGRESS_ALLOW` etc. reach `vmcontrol` today).

**Steps:** failing tests against a fake `httptest.Server` (request shape including bearer token; reply parsing; each hardening rule one case; error; timeout; 404 with and without `ttlSeconds`; both 404 codes); `cmd/cortex` env tests for the file defaults and the boot-failure rule. Run with the hostegress tags: from `cmd/cortex`, `TAGS=$(go -C ../../scripts/profile-tags run . hostegress); GOWORK=off go test -tags "$TAGS" ./...`. Implement, pass, commit `feat: moca credential client and settings in the moca driver`.

### Task T5: the credential cache

**Depends on:** T4 (wraps `CredClient.Lookup` this task adds)

**Files:**
- Create: `core/listener/vmcontrol/credcache.go`
- Test: `core/listener/vmcontrol/credcache_test.go`

**Interfaces:**
- Consumes: `CredClient.Lookup` from T4.
- Produces: `type CredCache struct{...}` with `func NewCredCache(c *CredClient) *CredCache`, `Get(ctx, session, host) ([]Credential, error)` (not-found is a valid empty result with its own TTL, not an error), and `DropSession(session string)`.

- Exactly moca's cache: key `(session, host)`. TTL from the reply clamped to 5-300 s from the start of the lookup, lowered to the earliest `expiresAt` of the credentials. A credential with less than 5 s left is dropped; when all are dropped the entry is the not-found one with a 5 s TTL. An empty list is cached; an error is not. 4096 entries, evict oldest-by-insertion when full. One lookup at a time per key (single-flight): a lookup runs on its own `context.Background()` with its own timeout, so a waiter that gives up gets its own `ctx.Err()` and does not cancel the lookup for the others. `DropSession` removes every entry of a session; the registry calls it from `Unregister`/`dropConn` when the last binding of that session ends (wire that call in `registry.go`, one line plus test).
- Tests use a fake `Lookup` func (make the client an interface field or a func field): TTL clamp, earliest-`expiresAt`, the 5 s drop and its 5 s TTL, errors not cached, the 4096 limit and eviction order, single lookup for concurrent waiters, a waiter that gives up, the drop at the last Unregister, and a log-capture test that no value appears in any output.

**Steps:** failing tests, implement, pass, commit `feat: moca credential cache with single-flight and session drop`.

### Task T6: vmBinding.Intercept and the vmTunnel

**Depends on:** T1 (`MinterOpts.ClampNotAfter`/`RefuseInvalidIssuer`), T2 (implements `Binding.Intercept`/`Tunnel`/`TunnelTLS`), T5 (uses `CredCache`)

**Files:**
- Create: `core/listener/vmcontrol/intercept.go`
- Modify: `core/listener/vmcontrol/handler.go` (vmBinding grows the Intercept method and a `creds *CredCache` field; construction in `registry.go` passes it)
- Test: `core/listener/vmcontrol/intercept_test.go`, `core/listener/vmcontrol/moca_rules_test.go`

**Interfaces:**
- Consumes: `pipeline.Binding.Intercept`/`Tunnel`/`TunnelTLS` (T2), `tlsbridge.TerminateGuest`, `MinterOpts{ClampNotAfter, RefuseInvalidIssuer}` (T1), `CredCache` (T5).
- Produces: `vmBinding` implements `Intercept`; `vmTunnel` implements `Tunnel`.

- `vmBinding.Intercept(w, r, host, port, dialAddr)`: look up `b.sid`'s credentials for `host` in the cache. On a lookup error: answer `503 credential_unavailable` in moca's shape (`mocaRefusal`), return `(_, false)`. When at least one credential is for `port`: return a `*vmTunnel`. Otherwise return `(nil, true)` — an opaque tunnel; `tls_bridge` is not consulted (the core guarantees that).
- `vmTunnel` holds: the credentials for the host (port-filtered at use), the guest connection's injection state (which prefix injected on an earlier request of this connection), and the TLS pieces.
- `TLS()`: a `tlsbridge.Minter` built once per driver over moca's CA (`NewFileSource` on the `MOCA_EGRESS_CA_*` settings; the source wrapper refuses when the CA files are missing — credentials URL set but no CA is a boot failure in `cmd/cortex/vmcontrol.go`), with `MinterOpts{ClampNotAfter: true, RefuseInvalidIssuer: true}`; `NextProtos: []string{"http/1.1"}`; `MinVersion: tls.VersionTLS12`; `RootCAs` = system roots plus `MOCA_EGRESS_UPSTREAM_CA` (or per T4's parse). A mint failure (invalid CA) surfaces as the handshake failing, which ends the connection; the refusal the guest already answered 200 to cannot be changed — moca's `503 leaf_unavailable` answer is the `Admit`-time check below in T7 when the CA is invalid at Intercept time: check CA validity in `Intercept` before returning the tunnel and answer `503 leaf_unavailable` then.
- `Outbound(w, r)`: moca's injection rules — the port filter (credentials whose port is the CONNECT's port); the path-confusion check (when a credential for the port has a prefix other than `/`, a raw path containing `\`, `;`, `%`, `#`, `//`, or a `.`/`..` segment gets `400 bad_request`, nothing sent); longest `pathPrefix` match on a `/` boundary; on a match, delete the guest's `Authorization`, then set each listed header; no match: pass unchanged. Revocation per connection: a prefix that injected earlier on this connection and has no credential now gets `401 credential_revoked` with `Connection: close`, and no fall back to `/`. Return `(nil, true)` on success (note unused, see Global Constraints).
- Tests with a fake cache: one case per injection rule (placeholder overwritten, keyed by session, port-scoped, selected by path prefix, sets every header, revoked mid-connection 401, pass-through with no match, path traversal refused).

**Steps:** failing tests, implement, pass, commit `feat: per-caller interception and credential injection in the moca driver`.

### Task T7: decrypted-request rules in Admit and Response

**Depends on:** T6 (reads the vmTunnel state and the tunnel context T6's connections set; changes the same `handler.go`)

**Files:**
- Modify: `core/listener/vmcontrol/handler.go`
- Test: `core/listener/vmcontrol/moca_rules_test.go`, `core/listener/vmcontrol/bridge_binding_test.go`

**Interfaces:**
- Consumes: T6's vmTunnel state (the tunnel's port-credential map, reachable from the request's tunnel context T2 set).
- Produces: behavior only.

- `vmBinding.Admit` for decrypted requests (`r.TLS != nil`): a request-target that is not origin-form (`r.RequestURI` not starting with `/`, or `r.URL.IsAbs()`) gets `400 bad_request`; `TRACE` and `TRACK` methods get `405 bad_request`; remove `Upgrade` and its `Connection` token so the core never starts a WebSocket on an intercepted connection (keep the existing deliberate WebSocket forwarding for non-intercepted VM connections — this rule applies only to requests arriving on a tunnel, detected via the tunnel context).
- `vmBinding.Admit` for a plain request (`r.TLS == nil`, not CONNECT) to a port that has a credential for that host: `403 plaintext_credential`, nothing dialed. The binding needs the host's credentials at Admit time: consult the same cache (a lookup here is cached; on a lookup error do not refuse the plain request — pass it through unchanged, matching "no credential, no rule").
- `vmBinding.Response`: an upstream `1xx` (other than a `101` the core already handles) or `101` on a tunnel request gets `502 upstream_unreachable` (return a refusal Action; the core closes the body and writes it through `Refusal`).

**Steps:** failing tests (one per rule, driven through the forward proxy over a real TLS tunnel like `bridge_binding_test.go` does), implement, pass, commit `feat: moca decrypted-request rules on VM tunnels`.

### Task T8: conformance list and driver docs

**Depends on:** T7 (the conformance suite tests the behavior T6 and T7 add; the list edit matches what that run shows — T7 transitively covers T6)

**Files:**
- Modify: `scripts/moca-conformance/known-failures.txt`
- Modify: `core/listener/vmcontrol/CLAUDE.md` (the env table row for `MOCA_EGRESS_CREDENTIALS_*`/`_CA_*`/`_UPSTREAM_CA`: from "not read yet" to read, with the file defaults and the two-CA difference)
- Test: none new (CI's `moca-conformance` job is the test).

- Run the suite the way CI does (build hostegress, clone moca at `scripts/moca-conformance/MOCA_COMMIT`, build the runner, run it, `sh scripts/moca-conformance/check.sh ...`). Remove from `known-failures.txt` each `# #2088` line whose case now passes. Cases that also wait for an audit event (`credential_injected_placeholder_overwritten`, `credential_revoked_mid_connection_401`, `lookup_error_503_no_dial`, `plaintext_http_credential_403`, `upstream_unverified_502`, `trace_refused_on_intercepted_conn`, `upstream_dropped_after_injection_502` — the issue's "cases that also need an audit event" row) stay listed even when the wire behavior is right, with the comment line changed to name #2089 as well: `<case> # #2089`. The `check.sh` run itself decides which is which; a case that passes with the suite means it comes off the list.
- Update the CLAUDE.md env-table row from the code as built (the PR review checks docs against code): names, defaults (`NONE_TTL_S` default 60, range 5-300; timeout default 3 s), file defaults under `CREDENTIALS_DIRECTORY`, and `MOCA_EGRESS_CREDENTIALS_CA` replacing vs `MOCA_EGRESS_UPSTREAM_CA` adding roots.

**Steps:** run the suite, edit the list to match exactly what fails, `sh scripts/moca-conformance/check_test.sh`, commit `feat: update moca conformance known failures for per-caller interception`.

---

## For a human after review

Nothing in this plan posts outside the repository. After both PRs merge:

- Check that CI's `moca egress conformance (hostegress)` job is green with the reduced `known-failures.txt`; the remaining `#2088`-adjacent cases wait on #2089 (audit events) and should be re-triaged there.
- #2090 (sandbox token on the same lookup) and #2089 (Outcome note, audit `credential` field) build on this seam; no action needed from a human beyond scheduling them.

## Gate

Run from the worktree root, one command:

```sh
(cd core && GOWORK=off go vet ./... && GOWORK=off go test ./...) && (cd cmd/cortex && GOWORK=off go vet ./... && TAGS=$(GOWORK=off go -C ../../scripts/profile-tags run . hostegress) && GOWORK=off go test -tags "$TAGS" ./...) && [ -z "$(gofmt -l core cmd/cortex)" ] && (cd core && GOWORK=off go mod tidy -diff) && (cd cmd/cortex && GOWORK=off go mod tidy -diff) && pre-commit run --from-ref 0c72588100a226c81b92a49fe753cfde22ab1bf6 --to-ref HEAD
```

Note: `core/listener/vmcontrol/server_test.go` skips its AF_UNIX binds on macOS; CI's Linux runners run them. The conformance suite itself runs only in CI (task T8 runs it once manually).

Gate check on the unchanged base (2026-12-04): `gofmt -l core cmd/cortex` empty; `GOWORK=off go vet ./...` in `core/` and `cmd/cortex` both pass. Test, tidy and pre-commit steps were not run here.
