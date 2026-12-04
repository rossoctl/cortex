# Plan: one refusal writer, and moca's refusal format and MOCA_EGRESS_ALLOW in the moca driver (#2086)

Issue: rossoctl/cortex#2086 (parent #2042, Part 1). Base: `main` at
`2cfe2d5c0a085da436081518d53d73e814a1c9e7`. The issue body is the spec. This plan
makes the open decisions and splits the work. Line numbers are from the base and can
move: find each place by name. #2087 (`Binding`) is merged in the base.

## Goal

- Every client-facing error answer of the forward proxy goes through one writer,
  `refuse`, in `core/listener/forwardproxy/refusal.go`.
- A request with a binding gets `Binding.Refusal(a, host)`. A request without one gets
  Cortex's JSON shape (or the MCP shape for plugin results), and egress codes also get
  `X-Cortex-Egress-Error: <code>`.
- `core/pipeline` has no moca identifier. The moca refusal builder is in
  `core/listener/vmcontrol`.
- `MOCA_EGRESS_ALLOW` is read only in the moca driver files of `cmd/cortex`.

## Decisions (made here, with reasons)

1. **Interface.** `core/pipeline/caller.go` adds to `Binding`:
   ```go
   // Refusal returns the answer for a refusal that the core or a plugin makes
   // for a request on this connection. a is the refusal in Cortex's shape (its
   // Violation keeps the code, the reason and any headers); host is the
   // destination host. A source that keeps Cortex's shape returns a.
   Refusal(a Action, host string) Action
   ```
   The type comment changes "Refusal (#2086) and Record (#2089) join this interface
   later" to "Record (#2089) joins this interface later".
2. **The moca builder is unexported.** `pipeline.MocaRefusal` moves to
   `core/listener/vmcontrol/refusal.go` as `func mocaRefusal(status int, code, name string) pipeline.Action`,
   with the same body and the same doc comment (HTML escape of `name` included). Reason:
   only `vmcontrol` calls it, and moca's repo does not import it.
3. **`vmBinding.Refusal(a, host)`** (in `vmcontrol/refusal.go`): `status, _, _ := a.Violation.Render()`;
   `code := a.Violation.Code`, or `"denied"` when empty; returns `mocaRefusal(status, code, host)`.
   It does not copy the plugin's headers. Reason: the issue says "returns
   `MocaRefusal(status, code, host)` from `a`'s `Violation`", and moca's suite checks
   exact bytes. A nil `a.Violation` cannot reach it (the writer always passes one), so it
   does not check for nil.
4. **The writer** (new file `core/listener/forwardproxy/refusal.go`):
   ```go
   // refuse writes the refusal a to w for r. pctx is non-nil only at a site that wrote a
   // plugin result with WriteRejectionForRequest, so that the MCP rewrite can run.
   func refuse(w http.ResponseWriter, r *http.Request, a pipeline.Action, pctx *pipeline.Context)
   ```
   - It copies `*a.Violation` before it changes it (plugins can share the pointer). An
     empty `Code` becomes `"denied"`.
   - `host := requestHost(r)` (`identity.go`). This is the host `Admit` gets: the CONNECT's
     host, the request's host, and for a decrypted request the tunnel's host (its
     `r.URL.Host` is the tunnel authority). Reason: one rule, and the same host as `Admit`.
   - With `pipeline.BindingFrom(r.Context())`: `httpx.WriteRejection(w, b.Refusal(a, host))`.
     No MCP rewrite.
   - Without one: when the code is one of `destination_denied`, `destination_private`,
     `upstream_unverified`, `upstream_unreachable` (a package-level `map[string]bool`,
     `egressCodes`), `w.Header().Set(headerEgressError, code)`. Then
     `httpx.WriteRejectionForRequest(w, a, pctx)` when `pctx != nil`, else
     `httpx.WriteRejection(w, a)`.
   - Constant for the new egress code: `const codeUpstreamUnreachable = "upstream_unreachable"`
     in `refusal.go`. The other three exist (`"destination_denied"` is a literal in
     `record.go`; `pipeline.ErrorKindDestinationPrivate`, `pipeline.ErrorKindUpstreamUnverified`).
5. **Sites and codes.** Each site below calls `refuse`. Status stays as today unless the
   row says so. `pctx` is passed only in the rows marked MCP.

   | Site (function) | Status | Code | Reason (the `message`) |
   |---|---|---|---|
   | `record.go` `egressAllowRefusal` builder | 403 | `destination_denied` | `destination not on the egress allow list` (uses `pipeline.DenyStatus`, not the moca builder) |
   | `server.go` `serveOutbound` egress allow gate and redirect re-check, `tunnel.go` `handleConnect` egress allow gate | 403 | `destination_denied` | as above |
   | `server.go` egress-guard refusal (`destination_private`), `tunnel.go` `refuseConnect` | 403 | `destination_private` | unchanged text |
   | `tunnel.go` fail-closed verify | 502 | `upstream_unverified` | `upstream certificate did not verify` (`pipeline.DenyStatus`) |
   | `server.go` `client.Do` error (`{"error":"bad gateway"}`) | 502 | `upstream_unreachable` | `upstream request failed` |
   | `tunnel.go` CONNECT resolve failure and dial failure (both `bad gateway`) | 502 | `upstream_unreachable` | `upstream request failed` |
   | `tunnel.go` `refuseMisdirected` | 421 | `misdirected_request` (`pipeline.ErrorKindMisdirectedRequest`) | `misdirectedBody` without its newline. The constant goes; the reason is a literal |
   | `server.go` request body read (`bodyread.Rejection`) | 400 or 413 | `bad_request` (400), `request_too_large` (413) | `request body unreadable` / `request body too large` |
   | `tunnel.go` hijack not supported | 500 | `connect_unsupported` | `connect not supported by listener` |
   | `identity.go` `admit`, empty `SessionID` | 500 | `binding_error` | `binding returned no session` |
   | `server.go` `bufferResponseBody`, read error / too large | 502 | `upstream_body_unreadable` / `upstream_body_too_large` | `response body read error` / `response body too large` |
   | `upgrade.go` `declineResponsesWebSocket` | 426 | `upgrade_declined` (`pipeline.ErrorKindUpgradeDeclined`) | see decision 6 |
   | `upgrade.go` `failUpgradedWebSocket` | 502 | `websocket_relay_failed` | `the origin's upgrade could not be relayed` |
   | `websocket.go` handshake error | 502 | `upstream_unreachable` | `upstream request failed` |
   | `websocket.go` 101 with no writable connection | 502 | `websocket_no_connection` | `the origin's 101 carried no writable connection` |
   | `websocket.go` unexpected extension | 502 | `websocket_extension_unexpected` | `the origin negotiated a WebSocket extension that was not offered` |
   | `hop.go` `gatewayUnavailable` | 503 | `gateway_unavailable` (`pipeline.ErrorKindGatewayUnavailable`) | `gateway unavailable` |
   | `egress.go` (praxis egress listener) guard refusal | 403 | `destination_private` | unchanged; drop its own `Set(headerEgressError, ...)` line, the writer sets it |
   | `egress.go` upstream failure | 502 | `fail.Kind` | `upstream request failed`. Keep the `Set(headerEgressError, fail.Kind)` line: `fail.Kind` is often not one of `egressCodes`, and cortex-gateway reads the header |
   | `egress.go` token mismatch | 403 | `egress_token_invalid` | `egress token does not match` |
   | `egress.go` bad destination | 400 | `bad_request` | `bad ` + `headerDest` |
   | `server.go` plugin reject, translation refusal; `tunnel.go` CONNECT plugin reject | plugin's | plugin's | plugin's. **MCP**: pass `pctx` |
   | `record.go` `rejectResponse` (response-phase plugin reject) | plugin's | plugin's | plugin's. Add an `r *http.Request` parameter and update its callers. No `pctx` (it used plain `WriteRejection`) |

   Reason for the new codes: the issue says these sites "keep their status and get a code
   that names their failure". The praxis `egress.go` sites never carry a binding.

   The issue gives `bad_request` (400) to `tunnel.go:362`. On the base, that line (now
   the hijack check in `handleConnect`) is a 500, not a body read. The plan keeps the 500
   and gives it `connect_unsupported`, because the issue's rule for these sites is "keep
   their status".

   The redirect re-check refuses the redirect target. `requestHost(r)` returns that host
   there, because the check runs after the redirect rewrote `r.URL.Host`. So `refuse`
   needs no host parameter.
6. **The 426 body stays byte for byte for clients without a binding.** Build its action
   as `pipeline.Action{Type: pipeline.Reject, Violation: &pipeline.Violation{Status: 426,
   Code: pipeline.ErrorKindUpgradeDeclined, Reason: "WebSocket transport is not available
   through Cortex; use HTTPS", Body: []byte(declinedUpgradeBody), BodyType: "application/json"}}`.
   Reason: Codex reads that answer, and the body is already JSON. A bound request gets
   moca's shape from its binding.
7. **`refuseFailClosed` keeps closing the connection with no answer.** Add one comment
   line: the client has its 200 already and the bytes on the connection are TLS, so no
   HTTP answer can reach it.
8. **`MOCA_EGRESS_ALLOW` in `cmd/cortex`:**
   - Move `envEgressAllow` and `resolveEgressAllow` from `main.go` to `vmcontrol.go`
     (`//go:build include_driver_moca`), unchanged (strict `host:port` grammar).
   - `controlConfig` (moca build) gets `EgressAllow []string`. `resolveControlConfig`
     fills it with `resolveEgressAllow(nil, getenv)` after the uid check, and returns
     `fmt.Errorf("%s is required when %s is set", envEgressAllow, envControlSock)` when
     it is empty. Reason: the issue says the setting is required when the control socket
     is set, as in moca.
   - New `func egressAllowEntries(configured []string, cc controlConfig) []string` in
     `vmcontrol.go`: `configured` when non-empty, else `cc.EgressAllow`. In
     `vmcontrol_off.go`: returns `configured`.
   - `main.go`: `resolveEgressAllow(cfg.Listener.EgressAllowHosts, os.Getenv)` becomes
     `egressAllowEntries(cfg.Listener.EgressAllowHosts, ctrlCfg)`. Update the comment
     above it: no env fallback in general code.
   - `hostegress.go` `builtinConfig` keeps its own check as it is.
   - `egressallow_test.go` gets `//go:build include_driver_moca` (it then runs only with
     the `hostegress` tags).
9. **Release notes** go in the PR body under "Behavior change", with the three bullets of
   the issue, plus: "The forward proxy's other error answers (502, 421, 400, 413, 500, 503)
   now have a JSON body `{"error": <code>, "message": <reason>}`."

## Tasks

### T1: `Binding.Refusal`, and moca's builder in the moca driver

Depends on: none.

Read `core/listener/vmcontrol/CLAUDE.md` first.

Files:
- `core/pipeline/caller.go`: decision 1.
- `core/pipeline/caller_test.go`: `stubBinding` gets `Refusal(a Action, _ string) Action { return a }`.
- `core/listener/forwardproxy/binding_test.go`: `testBinding` gets a field
  `refusal func(pipeline.Action, string) pipeline.Action` and
  `Refusal(a, host)`: calls `refusal` when set, else returns `a`. (T2 uses the field.)
- New `core/listener/vmcontrol/refusal.go`: decisions 2 and 3, and
  `var _ pipeline.Binding = (*vmBinding)(nil)` stays where it is.
- `core/listener/vmcontrol/handler.go` (`chargeRequest`) and `registry.go` (`conn_cap`):
  `pipeline.MocaRefusal` becomes `mocaRefusal`.
- Do NOT delete `pipeline.MocaRefusal` here (T2 does, with its last callers).

Tests (new `core/listener/vmcontrol/refusal_test.go`):
- `TestMocaRefusal`: copy of `core/pipeline/action_test.go` `TestMocaRefusal` (both
  parts, the escape case included), on `mocaRefusal`.
- `TestVMBindingRefusal`: table over `destination_denied` 403, `destination_private`
  403, `upstream_unverified` 502, `upstream_unreachable` 502, `misdirected_request` 421,
  `plaintext_credential` 403, `request_cap` 429, `conn_cap` 429, and an empty code (wants
  `denied`, status from `StatusFromCode("")`). Each input is `pipeline.DenyStatus(status, code, "x")`
  with a `Retry-After` header on one row. Render the result through `httptest.NewRecorder`
  and `httpx.WriteRejection`, and check the exact bytes: the status, `Content-Type: text/plain`,
  `X-Moca-Egress-Error: <code>`, body `<code>: <host>\n`, and no `Retry-After`.
- `caps_test.go` keeps `wantRefusal` as it is; its tests must pass unchanged.

Estimate: 180 lines.

### T2: the refusal writer in the forward proxy

Depends on: T1.

Files:
- New `core/listener/forwardproxy/refusal.go`: decision 4.
- `record.go`, `server.go`, `tunnel.go`, `identity.go`, `upgrade.go`, `websocket.go`,
  `hop.go`, `egress.go`, `bridging.go`: decisions 5, 6 and 7. After this, no non-test
  file in the package except `refusal.go` calls `http.Error` or `httpx.WriteRejection*`
  (the gate checks it).
- `server.go` comment on `EgressAllow` (about line 109-118): say the refusal is 403
  `destination_denied` in Cortex's JSON shape with `X-Cortex-Egress-Error`, and in the
  binding's shape on a bound connection.
- Remove the comments at the egress allow gates that say "the named 403 is the contract,
  not something to re-frame for MCP" only where they name moca; keep the reason (no MCP
  rewrite for the gate).
- `core/pipeline/action.go`: delete `MocaRefusal` and the `html` import if it is then unused.
- `core/pipeline/action_test.go`: delete `TestMocaRefusal` (T1 moved it).

Tests:
- New `core/listener/forwardproxy/refusal_test.go`:
  - Without a binding: `destination_denied` (CONNECT and plain), `destination_private`
    (CONNECT and plain, with the egress guard on and a loopback origin), and
    `upstream_unverified` (fail-closed) answer `application/json` with `error` = code, have
    `X-Cortex-Egress-Error: <code>` exactly once, and have no header whose name starts
    with `X-Moca-`.
  - Without a binding: a plugin reject on an MCP JSON-RPC request still answers the
    JSON-RPC 200 frame (as today).
  - With `testBinding{refusal: ...}` that returns a marker action (status 499, header
    `X-Test-Refusal: <code> <host>`): one case per site that a test can reach — the three
    egress allow sites, both `destination_private` sites, fail-closed verify,
    `upstream_unreachable` (plain `client.Do` to a closed port, CONNECT dial to a closed
    port), misdirected 421 on a bridged request, request body 413, plugin reject on a
    plain request, on a CONNECT and on a bridged request, a plugin reject on an MCP request
    (the marker, not the JSON-RPC frame), and a response-phase reject. Each checks the
    marker status, the code and host in the header, and that no `X-Cortex-Egress-Error`
    is set. The sites that a test cannot reach without a fault injection (hijack 500,
    `binding_error`, `bufferResponseBody`, the WebSocket and upgrade sites, `hop.go`) get
    no bound test: the "one writer" gate step and the `refuse` unit test cover them. The
    praxis `egress.go` sites never carry a binding, so they get no bound test. Use the existing helpers (`bindAll`, `rawConnect`, `withProbe`, the
    `egressallow_gate_test.go` and `failclosed_test.go` setups).
  - With a `testBinding` that returns its input: a plugin `DenyStatus` with
    `WWW-Authenticate` and `Retry-After` headers reaches the client with both headers.
  - Unit test of `refuse` with `httptest.NewRecorder`: an empty code becomes `denied`, and
    the caller's `Violation` is not changed.
- Rewrite `egressallow_gate_test.go` (`assertMocaRefusal` becomes an assert of the JSON
  shape and `X-Cortex-Egress-Error`), `failclosed_test.go` (about line 97),
  `misdirected_test.go`, and every test in the package that asserts a body this task
  changes (`{"error":"bad gateway"}`, `binding_error`, the 421 text). Find them with
  `grep -n 'bad gateway\|binding_error\|misdirectedBody\|X-Moca' core/listener/forwardproxy/*_test.go`.
- New `core/listener/vmcontrol/refusal_e2e_test.go`: through the stack of
  `newCappedStack` (`caps_test.go`) with the forward proxy's `EgressAllow` set, a guest
  request to an off-list host answers moca's exact refusal (403, `X-Moca-Egress-Error:
  destination_denied`, body `destination_denied: <host>\n`), and has no
  `X-Cortex-Egress-Error`. If `newCappedStack` cannot set `EgressAllow`, add an option to
  it; do not copy the stack.

Estimate: 1000 lines.

### T3: `MOCA_EGRESS_ALLOW` into the moca driver

Depends on: none.

Files: `cmd/cortex/main.go`, `cmd/cortex/vmcontrol.go`, `cmd/cortex/vmcontrol_off.go`,
`cmd/cortex/egressallow_test.go`, and the tests below. Decision 8.

Tests:
- `vmcontrol_test.go` (`TestResolveControlConfig`, the uid-list test near it, and the
  `base` map of `TestResolveControlConfigLimits`): every case that sets the socket and
  wants success also sets `envEgressAllow` (`"api.github.com:443"`); a new case with the socket and the uids and no
  allow list wants an error naming `MOCA_EGRESS_ALLOW`; a success case checks
  `cc.EgressAllow`.
- New `TestEgressAllowEntries` in `vmcontrol_test.go` (moca build): the field wins when
  both are set; the env list fills an empty field.
- `vmcontrol_off_test.go` (`TestResolveControlConfigIgnoresMocaEnv`, built without the
  moca driver, so with the `local` tags): with `MOCA_EGRESS_ALLOW` set,
  `egressAllowEntries(nil, cc)` is nil and `egressAllowEntries([]string{"a.test:443"}, cc)`
  is that list.
- `hostegress_test.go` still passes (it sets `envEgressAllow` already).

Estimate: 200 lines.

### T4: docs and config comments

Depends on: none.

Say what changes, in the words below. Do not name a line number.

- `core/config/config.go`, `ListenerConfig.SkipHosts` comment: "When EgressAllowHosts
  (or MOCA_EGRESS_ALLOW)" becomes "When EgressAllowHosts". `EgressAllowHosts` comment:
  the refusal is 403 `destination_denied`, body `{"error":"destination_denied","message":"destination not on the egress allow list"}`
  with the header `X-Cortex-Egress-Error: destination_denied`; on a connection that the
  moca driver hands over, the answer is moca's format. Replace the paragraph about the
  `MOCA_EGRESS_ALLOW` fallback with: "The hostegress build also reads MOCA_EGRESS_ALLOW
  (comma-separated host:port) when the VM control socket is set; this field wins when
  both are set. Other builds ignore MOCA_EGRESS_ALLOW."
- `docs/session-api.md` (the `destination_denied` paragraph): drop "or `MOCA_EGRESS_ALLOW`",
  and say the answer is the JSON shape with `X-Cortex-Egress-Error: destination_denied`,
  and moca's format (header `X-Moca-Egress-Error`, text/plain body
  `destination_denied: <host>`) only on a connection that the moca driver hands over.
- `docs/troubleshooting.md` (fail-closed bullet): `502` `upstream_unverified` with
  `X-Cortex-Egress-Error: upstream_unverified` and a JSON body.
- `cmd/README.md` (hostegress paragraph): `MOCA_EGRESS_ALLOW` is required whenever
  `MOCA_EGRESS_CONTROL_SOCK` is set, with or without `--config`, and
  `listener.egress_allow_hosts` wins when both are set. In the paragraph on other builds,
  add `MOCA_EGRESS_ALLOW` to the variables that they ignore.
- `core/listener/vmcontrol/CLAUDE.md`: add a row `MOCA_EGRESS_ALLOW` to the environment
  table: "Comma-separated `host:port` egress allow list. Required when the socket is set.
  `listener.egress_allow_hosts` wins when both are set." Add one paragraph: "Every refusal
  on a connection the driver hands over is in moca's format: `vmBinding.Refusal` turns the
  forward proxy's refusal into status, `X-Moca-Egress-Error: <code>`, `text/plain` body
  `<code>: <host>`."
- `docs/framework-architecture.md` (the line "Two methods join the interface later"):
  describe `Refusal(a Action, host string) Action` (decision 1's doc comment, in prose),
  and say `Record` (#2089) joins later.
- `docs/proxy-contract.md` lists none of these error bodies (checked on the base). No
  change there. The root `CLAUDE.md` lines that the issue names no longer state moca's
  format or setting (checked on the base). No change there.

Estimate: 80 lines.

### T5: known-failures of the conformance job

Depends on: T1, T2, T3.

File: `scripts/moca-conformance/known-failures.txt`.

Build `hostegress` and the runner as `.github/workflows/ci.yaml` job `moca-conformance`
does (moca at `scripts/moca-conformance/MOCA_COMMIT`), and run
`moca-egress-conformance -bin <cortex> -timeout 15s`. On macOS run it in a Linux
container (podman, a `golang` image at the Go version of `cmd/cortex/go.mod`). Remove
each listed case that now passes. Do not add a case. The `destination_private` cases
(`private_address_403`, `metadata_address_403_even_if_permitted`) stay until #2370. Run
`sh scripts/moca-conformance/check.sh` on the output; it must exit 0. For each line that
stays and is tagged `# #2086`, change the tag to `# #2370` (moca's resolver, timeouts and
header rules are #2370), except `off_allowlist_named_403`, which becomes `# #2089` (its
audit event). Change the section comment "(#2086)" to "(#2370)". If the suite cannot
run here, change nothing and say so in the task report: the PR's `moca-conformance` job
then names the stale lines, and the fix round removes them.

Estimate: 15 lines.

## PRs

Total estimate: 1475 counted lines (the plan file does not count). One PR.

| PR | Title | Parent | Tasks | estLines |
|---|---|---|---|---|
| P1 | `Feat: Answer every refusal through one writer, and move moca's refusal format and MOCA_EGRESS_ALLOW into the moca driver` | "" | T1, T2, T3, T4, T5 | 1475 |

## Gate

From the worktree root:

```sh
test -z "$(gofmt -l core cmd/cortex)" \
&& (cd core && GOWORK=off go vet ./... && GOWORK=off go test -race -timeout 15m ./pipeline/... ./listener/httpx/... ./listener/forwardproxy/... ./listener/vmcontrol/...) \
&& TAGS="$(go -C scripts/profile-tags run . hostegress)" && LOCAL="$(go -C scripts/profile-tags run . local)" \
&& (cd cmd/cortex && GOWORK=off go vet ./... && GOWORK=off go vet -tags "$TAGS" ./... \
    && GOWORK=off go test -tags "$LOCAL" -run 'ResolveControlConfig|EgressAllow' . \
    && GOWORK=off go test -race -tags "$TAGS" -run 'ResolveControlConfig|EgressAllow|HostEgress' .) \
&& ! grep -rnE 'MocaRefusal|X-Moca-Egress-Error|MOCA_' --include='*.go' core/pipeline core/listener/forwardproxy core/listener/egressallow core/config cmd/cortex/main.go | grep -v '_test\.go:' | grep -vE '^[^:]+:[0-9]+:[[:space:]]*//' \
&& test -z "$(grep -lE 'http\.Error\(|httpx\.WriteRejection' core/listener/forwardproxy/*.go | grep -v -e '_test\.go$' -e '/refusal\.go$')" \
&& sh scripts/moca-conformance/check_test.sh \
&& pre-commit run --from-ref 2cfe2d5c0a085da436081518d53d73e814a1c9e7 --to-ref HEAD
```

The two `grep` steps are the issue's "Done when" check and the "one writer" check.
The format and vet steps (`gofmt -l core cmd/cortex`, `go vet` in `core`, and both
`go vet` runs in `cmd/cortex`) pass on the unchanged base, run from the worktree root as
written (checked 2026-12-04).
`server_test.go` in `vmcontrol` skips on macOS (seatbelt refuses `AF_UNIX` binds); CI runs
it on Linux.

## For a human after review

- Release notes: copy the PR body's "Behavior change" section (decision 9) into the
  release notes of the next release. Needs T2, T3.
- `pipeline.MocaRefusal` is removed exported API in `core`. The issue says moca's repo
  does not import it. Before the merge, confirm that no other repository that consumes
  `core` imports it. Needs T2.
