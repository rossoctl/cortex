# Cortex behind an egress proxy and as a multi-session ext_proc (#2214) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Close the six gaps A to F of issue #2214, so that Cortex runs behind an egress proxy (forward proxy in an agent VM) and as a multi-session `ext_proc` recorder in a gateway pod, with no change to laptop mode.

**Architecture:** New config fields in `core/config` (one task). The `ext_proc` listener (`core/listener/extproc`) gets session-by-header, the requester header, outbound-only mode and stamp handling. `cmd/cortex-envoy` gets the session archive. A new package `core/upstreamproxy` holds the parent-proxy logic. The forward proxy, the TLS bridge client and `cmd/cortex` use it. The forward proxy stamps `X-Cortex-*` headers when asked. A new distroless image `cortex-extproc`.

**Tech Stack:** Go 1.26, Envoy ext_proc v3 (`go-control-plane`), `golang.org/x/net/http/httpproxy` (already a `core` dependency), Docker, GitHub Actions.

**Spec:** issue rossoctl/cortex#2214 (`gh issue view 2214 --repo rossoctl/cortex`). Epic #2217 ("Who decides what", "Trust rule"). This plan names every decision that the issue leaves open.

**Base:** `73079e2352692d645705827aad4bb248e7beb6aa` (rossoctl/cortex main, 2026-12-02). Line numbers below are at this commit.

## Global Constraints

- Sign off every commit (`git commit -s`). End each commit message with `Assisted-By: Claude (Anthropic AI) <noreply@anthropic.com>`. No `Co-Authored-By` line.
- PR title: `<Prefix>: <Subject starting with uppercase>` (prefixes in `CONTRIBUTING.md`).
- **Laptop mode must not change.** With every new field unset: `Transport.Proxy` stays `nil` (never `http.ProxyFromEnvironment`), CONNECT dials directly, `NO_PROXY` is not read, no `X-Cortex-*` header goes upstream, and `cortex --local --write-config` writes the same bytes. Do not change `cmd/cortex/archive.go`. Do not add a new field to `builtinConfigYAML` or to anything `agentop setup` writes.
- Every new config field is `omitempty` in YAML and JSON. The new event field `stamped` is `omitempty`.
- **No cost when off:** the request path checks one value per request and does no other work.
- The forward proxy keeps `attribution.Strip(r.Header)` on the client request (`core/listener/forwardproxy/server.go:457`) whatever the new fields say.
- Frozen names stay: `x-authbridge-direction`, `authbridge-envoy`, `AUTHBRIDGE_*`.
- Log with `log/slog`. Tests wait on events, not on the clock (CONTRIBUTING.md "Tests and time"). No `time.Sleep`. Use an injected `now func() time.Time` for the per-minute cap.
- Mutation-check each new test: put the bug back, see the test fail, then restore.
- Read `docs/session-api.md` before you change `core/listener/extproc` recording or `core/model` session events.
- Go: in each module that you change, `GOWORK=off go vet ./...` and `gofmt -l <path>` are clean.

## Decisions the issue leaves open

1. **Config field names (Go / YAML).** In `config.ListenerConfig` (`core/config/config.go:965`): `UpstreamProxy string` / `upstream_proxy`, `StampAttribution bool` / `stamp_attribution`, `ExtProcOutboundOnly bool` / `ext_proc_outbound_only`, `ExtProcIdentityHeader string` / `ext_proc_identity_header`. In `config.SessionConfig` (`config.go:570`): `StampMaxNewPerMinute int` / `stamp_max_new_per_minute`, with the accessor `func (s SessionConfig) StampNewPerMinute() int` that returns 30 when the field is 0. A negative value is refused at validation. All are restart-only: the reloader refuses any `Listener` and any `Session` change (`core/reloader/reloader.go:619` and `:643`).
2. **Pinned session id in `ext_proc`.** Only when `Server.SessionIDHeaders != nil` (explicit list), `handleOutbound`/`handleOutboundBody` resolve the session once (header, else `ActiveSession()`, else `default`), and assign it to `pctx.OutboundSessionID` after the pipeline ran (the same rule as the forward proxy, `core/pipeline/context.go:269-287`). The request recorder uses the local value. The response and reject recorders use `attribution.FiledSession(pctx.OutboundSessionID, s.Sessions.ActiveSession)` (`core/attribution/filing.go`), as the forward proxy does at `core/listener/forwardproxy/record.go:116`. With no explicit list, the code path is the one at base, byte for byte.
3. **Naming header.** When a header names the session, the listener calls `pctx.SetAttribution(proc, "", <header name as listed>)` before the pipeline runs (`proc` is "" except for a stamp, Decision 5), sets `pctx.SessionSource = pipeline.SessionSourceHeader` and `pctx.SessionHeader = <header name>`. The row's `sessionHeader` field then comes from `pctx.NamingHeader()` (`core/listener/internal/sessionevent/sessionevent.go:138`).
4. **Stamp shape rule.** One function, `func validStamp(v string) bool` in a new file `core/listener/extproc/stamp.go`: length 1 to 128 bytes, every byte in `[A-Za-z0-9._:@-]`. No regexp (a byte loop). It applies to the value of `X-Cortex-Session` (only when that header is in `SessionIDHeaders`) and of `X-Cortex-Chain-Session`. Other `id_headers` entries keep the existing check of `session.IDHeaderFrom` (`core/session/idheader.go:163`), because the issue scopes the shape rule to stamps. `X-Cortex-Proc` is used when it is 1 to 256 bytes of printable ASCII (0x21 to 0x7E). Reason: process keys are not documented to match the session shape, and a printable-ASCII rule keeps control bytes out of logs and the TUI. A refused `X-Cortex-Session` value increments `stamp_rejected`, and the next listed header (or the fallback) applies. A refused proc or chain value is dropped without a count.
5. **Stamp pins.** When `X-Cortex-Session` named the row: `pctx.SetAttribution(<X-Cortex-Proc or "">, "", "X-Cortex-Session")` and `pctx.SetParent(<X-Cortex-Chain-Session or "">, "")`. Both setters are write-once.
6. **`stamped` is derived, no new `pipeline.Context` API.** A row is stamped when `http.CanonicalHeaderKey(pctx.NamingHeader()) == attribution.HeaderSession`. Add `Stamped bool` with tag `json:"stamped,omitempty"` to `model.SessionEvent` (`core/model/session.go`, beside `SessionHeader` at line 763). The `ext_proc` outbound recorders set `ev.Stamped = true` after they build the event. The forward proxy never sets it.
7. **Session-creation cap.** Per `extproc.Server`, a fixed one-minute window (`windowStart time.Time`, `newInWindow int`, under one `sync.Mutex`, clock from the unexported field `now func() time.Time`, `time.Now` when nil). A stamp names a "new" session when `s.Sessions.ViewFacts(id)` returns a nil view (the store has no `Has` method, and the listener calls `ViewFacts` for that id anyway). Over the cap: increment `stamp_sessions_capped`, and resolve as if no `X-Cortex-Session` came (the next listed header, or the fallback). The cap is `cfg.Session.StampNewPerMinute()`.
8. **Counters on `/stats`.** `extproc.Server` holds two `atomic.Uint64` and exposes `func (s *Server) StampStats() map[string]uint64` that returns `{"stamp_rejected": n, "stamp_sessions_capped": m}`. Add `observe.WithExtraStats(name string, fn func() map[string]uint64) Option` to `core/observe/statserver.go`. When set, the `/stats` JSON gets one more top-level key `name` with the map. `cmd/cortex-envoy` passes `observe.WithExtraStats("ext_proc", srv.StampStats)` through `bootstrap.StartStatServer`'s `opts`. `cmd/cortex` passes nothing, so the laptop `/stats` document is unchanged.
9. **Header removal in `ext_proc`.** Before `originalHeaders := pctx.Headers.Clone()`, delete from `pctx.Headers`: every `X-Cortex-*` attribution header (`attribution.Strip`) when `SessionIDHeaders != nil`, the identity header when it is set, and `x-authbridge-direction` when `OutboundOnly`. Then add their lowercase names to the response's `HeaderMutation.RemoveHeaders`. Do this through one new helper `func withRemovedHeaders(resp *extprocv3.ProcessingResponse, names []string) *extprocv3.ProcessingResponse`, which uses the same `CommonResponse` lookup as `withHeaderMutation` (`server.go:1038-1056`; move that switch into `func commonResponse(resp) *extprocv3.CommonResponse` and use it in both). Apply it also on the `SkipHosts` return paths, so a skipped host never receives the identity header or a stamp.
10. **Requester header.** The value goes through the shape rule of Decision 4 (128 bytes, `[A-Za-z0-9._:@-]+`, the same `validStamp`). A refused value gives a nil `pctx.Identity` and no count. Set before `Run`, only on the outbound path, only when `pctx.Identity == nil`.
11. **`pipeline.SubjectIdentity`.** `func SubjectIdentity(subject string) Identity` in a new file `core/pipeline/subject_identity.go`. Its `Subject()` returns `subject`, `ClientID()` returns "", `Scopes()` returns nil. #2087 item 4 uses the same helper. If it is in `core/pipeline` when you rebase, use it and drop this task's copy.
12. **Validation of the new fields** (in `validateListeners`, `core/config/validate.go:197`, and `validateSession`, `:259`). Each message names the field:
    - `listener.upstream_proxy`: `url.Parse` succeeds, scheme `http`, `Host` has a port (`net.SplitHostPort` succeeds, port not empty), `User == nil`, `Path` is "" or "/", no `RawQuery`, no `Fragment`. Also refused together with a non-nil `mtls` block: the mTLS dialer (`forwardproxy/server.go:336`) would do a TLS handshake with the parent. Reason: no deployment needs both, and a silent wrong dial is worse than a startup error.
    - `listener.ext_proc_identity_header`: a valid token (`httpguts.ValidHeaderFieldName` from `golang.org/x/net/http/httpguts`), not equal (case-insensitive) to any entry of `session.id_headers`, and not starting with `x-cortex-` (case-insensitive).
    - `listener.ext_proc_outbound_only: true` with `len(pipeline.inbound.plugins) > 0`: refused, the message names both `listener.ext_proc_outbound_only` and `pipeline.inbound`.
    - `session.stamp_max_new_per_minute` below 0: refused.
13. **Parent proxy package.** New package `core/upstreamproxy`, so that `tlsbridge` does not import `forwardproxy`. The forward proxy, `cmd/cortex` and the tests use it. Egress-guard rule: a dial to the parent's own `host:port` uses a plain `net.Dialer`. Every other dial keeps the guard. On a CONNECT through the parent, the forward proxy skips `EgressGuard.CheckAddr` on the target (`tunnel.go:390`): the target name may not resolve in the VM, and the parent owns that check. `listener.egress_allow_hosts` still applies (it judges the name before any dial).
14. **The transparent listener** (`forwardproxy/transparent.go`) is not changed. The issue names only plain, bridged and CONNECT paths. It keeps dialing `SO_ORIGINAL_DST` directly.
15. **Praxis egress client** (`cmd/cortex/main.go:1290`) gets the same `upOpts`, so it also uses the parent. On a laptop the field is unset, so nothing changes.
16. **Archive in `cortex-envoy`.** It opens when `cfg.Session.Archive.DirSet()` and `Enabled` is not an explicit `false`, and the session store exists. Open failure is a `slog.Warn`, not fatal (the same rule as `cmd/cortex/archive.go:85-91`). No `WithLedgerRetentionDays` (no ledger in this binary). Close order on shutdown: `sessions.Close()`, then `arch.Close()`.
17. **Image.** New file `cmd/cortex-envoy/Dockerfile.extproc`. Builder stage the same as `cmd/cortex-envoy/Dockerfile` lines 1-42 (same `golang:1.26-alpine@sha256:9ce231b28998b32e116927c61aa5c406183061d4f3f2d61b292c88e7f6bdf7ca`, same `GO_BUILD_TAGS` check, `CGO_ENABLED=0`). Runtime: `gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab` (looked up 2026-12-02, index digest). `COPY --from=builder /cortex-envoy /cortex-envoy`, `USER 65532:65532`, `ENTRYPOINT ["/cortex-envoy"]`. distroless/static already carries CA certificates. Matrix name `cortex-extproc`, `GO_BUILD_TAGS` from the `envoy` profile.
18. **Golden for laptop regression test 3.** `cmd/cortex/testdata/local-config.yaml.golden` holds `builtinConfigYAML("/golden/ca")`. `cmd/cortex/testdata/local-config.json.golden` holds what `/config` renders for that file after load: `cfg, err := config.Load(path)`, then `srv := observe.NewStatServer("", func() *config.Config { return cfg }, func() *auth.Stats { return &auth.Stats{} })` (`auth` is the package that `core/observe/statserver.go` imports for `StatsProvider`), `ln, _ := net.Listen("tcp", "127.0.0.1:0")`, `go srv.Serve(ln)`, `t.Cleanup(func() { _ = srv.Close() })`, and the golden is the exact body of `GET http://<ln.Addr()>/config`. This is the same handler (`json.Marshal` plus `redact.JSON`) that `cmd/cortex` serves through `rld.ConfigProvider()` (`cmd/cortex/main.go:1337`). **Make both goldens from the base commit**, not from the branch: `git worktree add /tmp/golden-2214 73079e2352692d645705827aad4bb248e7beb6aa`, copy the new test file in, run it with `-update`, copy the two golden files back. Then the test proves that the branch writes the same bytes as before.

## Review Focus

1. A client in an egress gateway sends `X-Cortex-Session` and the identity header itself, and no VM Cortex runs. Expected: the session filing follows the claim (it is a claim), `pctx.Identity` follows only the authorizer's header, and neither header reaches upstream. Test in T3: `TestExtProc_IdentityAndStampHeadersNeverGoUpstream`, also for a `skip_hosts` host.
2. `X-Cortex-Session: default` arrives at the recorder. Expected: files under `default` as if unstamped, no `stamped: true`. Test in T4: `TestExtProc_StampNamingDefaultIsNotStamped`.
3. The parent proxy answers CONNECT with `200` and also sends tunnel bytes in the same read (a server-first protocol behind it). Expected: those bytes reach the client, not lost in a buffer. Test in T6a: `TestDialTunnel_KeepsBytesAfterThe200`. ("Bytes before the tunnel opens" in the issue means bytes before the status line ends, which is an error. Bytes after the header block are tunnel bytes.)
4. `NO_PROXY` entry `*.internal` and a request to `api.internal:443`, and `NO_PROXY=*`. Expected: direct for both, per `httpproxy` semantics. Test in T6a: `TestParent_NoProxyPatterns`.
5. An `ext_proc` request with a body (body phase, `handleOutboundBody`) and an explicit list. Expected: the same session pin, identity and header removal as the header-only phase. Tests in T3 run every case for both phases (table over `bodyPhase bool`).

---

## Tasks

### Task T1: Config fields and validation

**Depends on:** none

**Files:**
- Modify: `core/config/config.go` (ListenerConfig at 965, SessionConfig at 570)
- Modify: `core/config/validate.go` (`validateListeners` 197, `validateSession` 259)
- Test: `core/config/validate_dam_test.go` (new)
- Test: `core/reloader/reloader_restart_fields_test.go` (new)

**Interfaces:**
- Produces: `ListenerConfig.UpstreamProxy string`, `ListenerConfig.StampAttribution bool`, `ListenerConfig.ExtProcOutboundOnly bool`, `ListenerConfig.ExtProcIdentityHeader string`, `SessionConfig.StampMaxNewPerMinute int`, `func (s SessionConfig) StampNewPerMinute() int` (30 when 0). Tags exactly as in Decision 1, all with `,omitempty` in `yaml` and `json`.

- [ ] **Step 1: Write failing tests.** `TestValidate_UpstreamProxy` (table): accepts `http://100.96.0.1:3128`, `http://proxy:8080/`. Refuses with an error that contains `listener.upstream_proxy`: `https://p:1`, `socks5://p:1`, `http://p` (no port), `http://u:p@p:1`, `http://p:1/x`, `http://p:1?q=1`, and `http://p:1` together with `mtls: {}`. `TestValidate_ExtProcIdentityHeader`: accepts `x-requester`. Refuses `bad header`, `x-cortex-who`, and `x-platform-session` when `session.id_headers: [x-platform-session]`. `TestValidate_OutboundOnlyWithInbound`: `ext_proc_outbound_only: true` plus one inbound plugin is refused, the error contains both `listener.ext_proc_outbound_only` and `pipeline.inbound`. `TestValidate_StampMaxNegative`: `-1` refused. `TestSessionConfig_StampNewPerMinuteDefault`: 0 gives 30, 5 gives 5. `TestNewFieldsOmitEmpty`: `yaml.Marshal` and `json.Marshal` of a zero `ListenerConfig` and zero `SessionConfig` contain none of the five new keys.
- [ ] **Step 2: Write `TestReloader_RefusesNewRestartOnlyFields`** in `core/reloader`: for each of the five fields, a reload whose only change is that field is refused by `validateReloadable` (`reloader.go:619`/`:643`), and the error names `listener` or `session`.
- [ ] **Step 3: Run** `GOWORK=off go -C core test ./config/ ./reloader/ -run 'UpstreamProxy|IdentityHeader|OutboundOnly|StampMax|StampNewPerMinute|OmitEmpty|RestartOnlyFields'`. Expected: FAIL (fields missing).
- [ ] **Step 4: Add the fields and validation** per Decisions 1 and 12. Each field gets a doc comment. The `ExtProcIdentityHeader` comment states the trust rule: "Set it only when an authorizer before ext_proc always overwrites or removes the client's copy. Cortex cannot check who set the header." The `UpstreamProxy` comment states: explicit, never `HTTPS_PROXY`, because on a laptop `HTTPS_PROXY` points at Cortex itself.
- [ ] **Step 5: Run** the Step 3 command. Expected: PASS. Then `GOWORK=off go -C core test ./config/... ./reloader/...`.
- [ ] **Step 6: Commit** `feat(config): Add listener fields for egress-proxy and ext_proc deployments`.

### Task T2: `pipeline.SubjectIdentity`

**Depends on:** none

**Files:**
- Create: `core/pipeline/subject_identity.go`
- Test: `core/pipeline/subject_identity_test.go`

**Interfaces:**
- Produces: `func SubjectIdentity(subject string) Identity`.

- [ ] **Step 1: Test** `TestSubjectIdentity`: `SubjectIdentity("member")` has `Subject() == "member"`, `ClientID() == ""`, `Scopes() == nil`. `SnapshotIdentity` (`core/pipeline/snapshot_context.go:43`) of it gives subject `member`.
- [ ] **Step 2: Run, see FAIL, implement** (an unexported string type with three methods), **run, see PASS.**
- [ ] **Step 3: Commit** `feat(pipeline): Add SubjectIdentity`.

### Task T3: `ext_proc` sessions by header, requester header, outbound-only (parts A and E)

**Depends on:** T1, T2

**Files:**
- Modify: `core/listener/extproc/server.go` (Server struct 42-57, `Process` 196-230, recorders 416-497, `handleOutbound` 499, `handleOutboundBody` 550, `withHeaderMutation` 981-1060)
- Create: `core/listener/extproc/stamp.go` (`validStamp`, used by T4 too)
- Modify: `cmd/cortex-envoy/main.go` (`newExtProcServer` 430, `startGRPCExtProc` 444, its call at 344)
- Modify: `cmd/cortex-envoy/extproc_grpc_test.go:68` (new signature)
- Test: `core/listener/extproc/session_header_test.go`, `core/listener/extproc/identity_header_test.go`, `core/listener/extproc/outbound_only_test.go` (new)

**Interfaces:**
- Consumes: T1 fields, `pipeline.SubjectIdentity` (T2).
- Produces (new exported `extproc.Server` fields): `SessionIDHeaders []string` (nil = old behaviour), `IdentityHeader string`, `OutboundOnly bool`. Unexported: `func validStamp(v string) bool`, `func withRemovedHeaders(resp *extprocv3.ProcessingResponse, names []string) *extprocv3.ProcessingResponse`, `func commonResponse(resp *extprocv3.ProcessingResponse) *extprocv3.CommonResponse`, and `func (s *Server) resolveOutboundSession(pctx *pipeline.Context) (sid, header string)`, which T4 extends.
- Produces in `cmd/cortex-envoy`: `func newExtProcServer(es *extproc.Server) *grpc.Server` and `func startGRPCExtProc(es *extproc.Server, addr string) *grpc.Server`. `main` builds one `*extproc.Server` with `SessionIDHeaders: cfg.Session.IDHeaders` (raw field, so nil stays nil), `IdentityHeader: cfg.Listener.ExtProcIdentityHeader`, `OutboundOnly: cfg.Listener.ExtProcOutboundOnly`, plus the existing fields. T4 and T5 use this variable, named `extProcSrv`.

- [ ] **Step 1: Write failing tests** with the existing helpers in `support_test.go`. Run each case for header-only and body phase (Review Focus 5):
  - `TestExtProc_HeaderSessionsSeparate`: `SessionIDHeaders: []string{"x-platform-session"}`. Two requests with `a` and `b` file their request and response rows in sessions `a` and `b`. Rows carry `sessionHeader: x-platform-session`, and `pctx.SessionSource == pipeline.SessionSourceHeader`.
  - `TestExtProc_HeaderSessionFirstEvent`: the session `a` does not exist yet, and the request still files under `a` (no `default`).
  - `TestExtProc_NoHeaderFallsBackToActive`: explicit list, a request with no header files in the active session.
  - `TestExtProc_NilListKeepsOldBehaviour`: `SessionIDHeaders: nil`, a request with `x-platform-session: a` files in the active session (as at base), and `pctx.OutboundSessionID == ""`.
  - `TestExtProc_ResponseFilesUnderPinnedSession`: request names `a`, then another request makes `b` active, then the first request's response files under `a`.
  - `TestExtProc_AttributionHeadersStripped`: explicit list, a request with `X-Cortex-Session` and `X-Cortex-Proc` gets both lowercase names in `RemoveHeaders`.
  - `TestExtProc_IdentityHeader`: `IdentityHeader: "x-requester"`. `x-requester: member` gives `pctx.Identity.Subject() == "member"`, `x-requester` in `RemoveHeaders`, and the recorded row has `identity.subject == "member"`. Missing header, a 129-byte value, and `mem ber` each give nil `pctx.Identity`. With `IdentityHeader: ""`, `x-requester: member` gives nil `pctx.Identity` and is not removed. Inbound requests never read it.
  - `TestExtProc_IdentityAndStampHeadersNeverGoUpstream` (Review Focus 1): also for a host in `SkipHosts`.
  - `TestExtProc_OutboundOnly`: `OutboundOnly: true`, a request with `x-authbridge-direction: inbound` runs the outbound pipeline (a recording plugin sees `pipeline.Outbound`), and `x-authbridge-direction` is in `RemoveHeaders`. Two `x-authbridge-direction` entries do not give a 400. With `OutboundOnly: false`, `inbound` runs the inbound pipeline and duplicates give 400 (as today).
- [ ] **Step 2: Run** `GOWORK=off go -C core test ./listener/extproc/ -run 'HeaderSession|NoHeaderFalls|NilList|PinnedSession|AttributionHeaders|IdentityHeader|NeverGoUpstream|OutboundOnly'`. Expected: FAIL.
- [ ] **Step 3: Implement.** In `Process`: when `s.OutboundOnly`, set `direction = ""` and skip the duplicate check (one `if` around lines 198-210). In both outbound handlers, after `ResolveClient()` and before the `SkipHosts` gate, compute the strip list (Decision 9). After the gate, when `SessionIDHeaders != nil`, call `resolveOutboundSession` (first non-empty valid header through `session.IDHeaderFrom(h, []string{name})` per name, else `ActiveSession()`, else `session.DefaultSessionID`), load `ViewFacts(sid)` into `pctx.Session`/`SessionID`/facts when held, set `SessionSource`/`SessionHeader`/`SetAttribution` (Decision 3). Set `pctx.Identity` (Decision 10). Run the pipeline. Then set `pctx.OutboundSessionID = sid` and record. Keep the nil-list branch as the base code. The recorders take the sid per Decision 2.
- [ ] **Step 4: Update `cmd/cortex-envoy`** to the new `newExtProcServer`/`startGRPCExtProc` signatures and fix `extproc_grpc_test.go:68`.
- [ ] **Step 5: Run** the Step 2 command, then `GOWORK=off go -C core test -race ./listener/extproc/...` and, from `cmd/cortex-envoy`, `GOWORK=off go test -race -tags "$(go -C ../../scripts/profile-tags run . envoy)" ./...`. Expected: PASS.
- [ ] **Step 6: Commit** `feat(extproc): File outbound events by session header and read the requester header`.

### Task T4: Stamp handling in the `ext_proc` recorder (part D, recorder side)

**Depends on:** T1, T3

**Files:**
- Modify: `core/listener/extproc/server.go` (`resolveOutboundSession`, the three outbound recorders)
- Modify: `core/listener/extproc/stamp.go` (cap, counters, `StampStats`)
- Modify: `core/model/session.go` (`SessionEvent`, near line 763)
- Modify: `core/observe/statserver.go` (`WithExtraStats`, `handleStatsFactory` 175)
- Modify: `cmd/cortex-envoy/main.go` (set `StampMaxNewPerMinute`, pass the stats option)
- Test: `core/listener/extproc/stamp_test.go`, `core/observe/statserver_extra_test.go` (new)

**Interfaces:**
- Consumes: `resolveOutboundSession`, `validStamp`, `extProcSrv` (T3). `SessionConfig.StampNewPerMinute()` (T1).
- Produces: `extproc.Server.StampMaxNewPerMinute int`, `func (s *Server) StampStats() map[string]uint64`, `model.SessionEvent.Stamped bool` (`json:"stamped,omitempty"`), `func observe.WithExtraStats(name string, fn func() map[string]uint64) observe.Option`.

- [ ] **Step 1: Write failing tests** in `stamp_test.go` (`SessionIDHeaders: []string{"x-cortex-session", "x-platform-session"}`, cap 2, fake clock):
  - `TestStamp_PinsProcAndParent`: `X-Cortex-Session: s1`, `X-Cortex-Proc: claude-code@771.1`, `X-Cortex-Chain-Session: p1` gives a row in `s1` with `proc == "claude-code@771.1"`, `parentSession == "p1"`, `sessionHeader == "x-cortex-session"`, `stamped == true`.
  - `TestStamp_ShapeRule`: a 129-byte value and `a/b` are ignored (row files by `x-platform-session` when present, else the active session) and `StampStats()["stamp_rejected"]` grows by one each. `pending:claude-code@771.1796068118660000000` is accepted.
  - `TestStamp_CapNewSessions`: with cap 2, the third new id within one minute files as unstamped and `stamp_sessions_capped == 1`. A stamp that names an existing session past the cap is still accepted. After the clock moves 61 s, a new id is accepted again.
  - `TestStamp_UnstampedRowHasNoField`: the JSON of an unstamped row has no `"stamped"` key.
  - `TestExtProc_StampNamingDefaultIsNotStamped` (Review Focus 2).
  - In `statserver_extra_test.go`: `TestStatServer_ExtraStats`: with `WithExtraStats("ext_proc", fn)`, `/stats` JSON has `ext_proc.stamp_rejected`. Without the option, the body equals the base body (no `ext_proc` key).
- [ ] **Step 2: Run** `GOWORK=off go -C core test ./listener/extproc/ ./observe/ -run 'Stamp|ExtraStats'`. Expected: FAIL.
- [ ] **Step 3: Implement** Decisions 4 to 8. `X-Cortex-Session` with value `default` counts as no stamp (the next header applies) without a `stamp_rejected` count.
- [ ] **Step 4: Wire `cmd/cortex-envoy`:** `extProcSrv.StampMaxNewPerMinute = cfg.Session.StampNewPerMinute()`, and add `observe.WithExtraStats("ext_proc", extProcSrv.StampStats)` to the `bootstrap.StartStatServer` call (main.go:349).
- [ ] **Step 5: Run** the Step 2 command and the T3 Step 5 commands. Expected: PASS.
- [ ] **Step 6: Commit** `feat(extproc): Accept X-Cortex stamps as untrusted session claims`.

### Task T5: Session archive in `cortex-envoy` (part B)

**Depends on:** none (it edits other lines of `cmd/cortex-envoy/main.go` than T3 and T4: the store, the sessionapi block and the shutdown. Merge by hand if the hunks touch)

**Files:**
- Create: `cmd/cortex-envoy/archive.go`
- Modify: `cmd/cortex-envoy/main.go` (after the store at 313, sessionapi at 361, shutdown at 405)
- Test: `cmd/cortex-envoy/archive_test.go`

**Interfaces:**
- Produces: `func openEnvoyArchive(cfg *config.Config, sessions *session.Store) *archive.Archive` (nil when off or when open fails).

- [ ] **Step 1: Test** `TestEnvoyArchive_SurvivesRestart`: config with `session.archive.dir: <t.TempDir()>`. Store 1 plus archive: append two events to session `s1`, then `sessions.Close()`, `arch.Close()`. Store 2 plus a new archive on the same dir, and a `sessionapi.New(...)` handler with `sessionapi.WithArchive(arch2)` served by `httptest`: `GET /v1/sessions?archived=true` lists `s1`, and its detail has both events. `TestEnvoyArchive_OffWithoutDir`: no dir gives nil. `TestEnvoyArchive_OffWhenDisabled`: dir set and `enabled: false` gives nil.
- [ ] **Step 2: Run, see FAIL.** `GOWORK=off go -C cmd/cortex-envoy test -tags "$(go -C scripts/profile-tags run . envoy)" -run EnvoyArchive .`
- [ ] **Step 3: Implement** Decision 16: `archive.Open(dir, archive.WithRetentionDays(ac.RetentionDays), archive.WithMaxBytes(ac.MaxBytes))`, `sessions.AddRecorder(arch)`, `slog.Info` with dir and the "holds raw prompts" note as `cmd/cortex/archive.go:101-104` does. In `main`: pass `sessionapi.WithArchive(arch)` when non-nil. On shutdown, close `arch` after `sessions.Close()`.
- [ ] **Step 4: Run, see PASS.** Then the full `cmd/cortex-envoy` test command of T3 Step 5.
- [ ] **Step 5: Commit** `feat(cortex-envoy): Keep a session archive when session.archive.dir is set`.

### Task T6a: Package `core/upstreamproxy` (part C, logic)

**Depends on:** none

**Files:**
- Create: `core/upstreamproxy/upstreamproxy.go`
- Test: `core/upstreamproxy/upstreamproxy_test.go`

**Interfaces:**
- Produces:
  - `type Parent struct` (unexported fields: parsed URL, `host:port` address, the `httpproxy` func).
  - `func New(raw string, getenv func(string) string) (*Parent, error)`: `raw` is the validated `listener.upstream_proxy`. Reads `NO_PROXY`, else `no_proxy`, through `getenv` once. Builds `httpproxy.Config{HTTPProxy: raw, HTTPSProxy: raw, NoProxy: <value>}.ProxyFunc()`.
  - `func (p *Parent) Proxy(req *http.Request) (*url.URL, error)`: for `http.Transport.Proxy`. Returns nil for a loopback IP, `localhost` and `*.localhost`, whatever `NO_PROXY` says. Else the `httpproxy` answer.
  - `func (p *Parent) Bypass(hostport string) bool`: true when `Proxy` would return nil for `https://<hostport>`.
  - `func (p *Parent) Addr() string`: the parent `host:port`.
  - `func (p *Parent) DialTunnel(target string, timeout time.Duration) (net.Conn, error)`: dials the parent, sends `CONNECT <target> HTTP/1.1\r\nHost: <target>\r\n\r\n`, reads the response with `http.ReadResponse` on a `bufio.Reader`, returns a conn on status 200 only. The returned conn first yields any bytes the reader already buffered (Review Focus 3). Any other status, or a malformed status line, is an error with the text `upstream proxy <addr>: ...`. The whole handshake has a deadline of `timeout`, cleared on success.
  - `func (p *Parent) DialContext(guarded func(ctx context.Context, network, addr string) (net.Conn, error)) func(ctx context.Context, network, addr string) (net.Conn, error)`: when `addr == p.Addr()`, dials with a plain `net.Dialer`. Else it calls `guarded` (or a plain `net.Dialer` when `guarded` is nil).

- [ ] **Step 1: Write failing tests** with a fake parent on `127.0.0.1:0` (a goroutine that answers CONNECT and then echoes): `TestDialTunnel_Echo` (bytes round-trip), `TestDialTunnel_Refused` (parent answers 403, error contains `upstream proxy` and `403`), `TestDialTunnel_GarbageBeforeStatus` (parent sends `hello\r\n`, error), `TestDialTunnel_KeepsBytesAfterThe200` (parent sends `HTTP/1.1 200 OK\r\n\r\nBANNER` in one write, the client reads `BANNER`), `TestParent_LoopbackNeverProxied` (`127.0.0.1:80`, `[::1]:443`, `localhost:8080` bypass with `NO_PROXY=""`), `TestParent_NoProxyPatterns` (Review Focus 4, plus `no_proxy` lowercase is read when `NO_PROXY` is empty), `TestParent_ReadsEnvOnce` (the getenv stub counts calls: 1 or 2 calls inside `New`, 0 after), `TestParent_DialContextSkipsGuardForParent` (the guarded stub is not called for `p.Addr()`, and is called for another address).
- [ ] **Step 2: Run** `GOWORK=off go -C core test ./upstreamproxy/`. Expected: FAIL (no package).
- [ ] **Step 3: Implement** the interface above.
- [ ] **Step 4: Run** `GOWORK=off go -C core test -race ./upstreamproxy/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(upstreamproxy): Add a parent HTTP proxy for Cortex's own egress`.

### Task T6b: Use the parent in the forward proxy, the TLS bridge and `cmd/cortex` (part C, wiring)

**Depends on:** T1, T6a

**Files:**
- Modify: `core/listener/forwardproxy/server.go` (options near 282-292, `NewServer` 298-350, a new `Server.UpstreamProxy *upstreamproxy.Parent` field)
- Modify: `core/listener/forwardproxy/tunnel.go` (`dialUpstream` 63-95, `tunnelOrDial` 103, guard check 390)
- Modify: `core/tlsbridge/upstream.go` (new option)
- Modify: `cmd/cortex/main.go` (near 985-988 for `upOpts`, near 1171 for `forwardproxy.NewServer`)
- Test: `core/listener/forwardproxy/upstream_proxy_test.go`, `core/tlsbridge/upstream_proxy_test.go`, `cmd/cortex/upstream_proxy_test.go` (new)

**Interfaces:**
- Consumes: `upstreamproxy.Parent` (T6a), `ListenerConfig.UpstreamProxy` (T1).
- Produces: `func forwardproxy.WithUpstreamProxy(p *upstreamproxy.Parent) forwardproxy.Option`, `func tlsbridge.WithProxy(fn func(*http.Request) (*url.URL, error)) tlsbridge.UpstreamOption`, and in `cmd/cortex`: `func upstreamParent(cfg *config.Config) (*upstreamproxy.Parent, error)` (nil, nil when the field is empty, and then `os.Getenv` is never called).

- [ ] **Step 1: Write failing tests.**
  - forwardproxy: `TestUpstreamProxy_PlainRequestGoesThroughParent` (a fake HTTP proxy records the absolute-form request), `TestUpstreamProxy_ConnectTunnelsThroughParent` (echo through the fake parent), `TestUpstreamProxy_RefusedConnectIs502` (parent answers 403, client gets the dial-error answer and the tunnel row names the parent), `TestUpstreamProxy_LoopbackAndNoProxyDirect`, `TestUpstreamProxy_GuardDoesNotJudgeParent` (guard on, parent at `127.0.0.1` which the guard refuses, target `example.test:443`: the tunnel works through the parent, and a direct `NO_PROXY` target in a private range is still refused).
  - tlsbridge: `TestUpstreamClient_WithProxy` (the client's `Transport.Proxy` is the given func), `TestUpstreamClient_NoProxyByDefault` (`Transport.Proxy == nil`).
  - cmd/cortex: `TestUpstreamParent_BridgeAndProbeUseParent`: build `upOpts` the way `main` does, the bridged request and the `verifyUpstream` HEAD probe both reach the fake parent as `CONNECT host:443`. `TestUpstreamParent_UnsetReadsNoEnv`: empty field gives nil and a getenv stub sees 0 calls.
  - **Laptop regression test 1** `TestLaptop_EnvProxyIgnoredWhenUnset` (in `core/listener/forwardproxy/upstream_proxy_test.go` for plain and CONNECT, and in `cmd/cortex/upstream_proxy_test.go` for the bridge client): `t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9")`, `t.Setenv("HTTP_PROXY", same)`, `t.Setenv("NO_PROXY", "")`, every new field unset. A plain request, a bridged request through `tlsbridge.NewUpstreamClient(nil, false, upOpts...)`, and a CONNECT tunnel all reach the origin directly.
- [ ] **Step 2: Run** `GOWORK=off go -C core test ./listener/forwardproxy/ ./tlsbridge/ -run 'UpstreamProxy|UpstreamClient_|EnvProxyIgnored'`. Expected: FAIL.
- [ ] **Step 3: Implement.** `NewServer`: when a parent is set, `transport.Proxy = p.Proxy` and wrap the dialer: `transport.DialContext = p.DialContext(<guard DialContext or nil>)`. `dialUpstream` and `tunnelOrDial`: when a parent is set and `!p.Bypass(target)`, call `p.DialTunnel(target, connectDialTimeout)` instead of `dialTCP`. At `tunnel.go:390`, skip `CheckAddr` when the target goes through the parent (Decision 13). `tlsbridge.WithProxy` sets `Transport.Proxy`, and the dial option wraps with `p.DialContext` in `cmd/cortex` so the bridge's guard also does not judge the parent. `cmd/cortex`: build the parent once, before `upOpts`, then `upOpts = append(upOpts, tlsbridge.WithProxy(parent.Proxy))` and replace the dial option with `parent.DialContext(egress.DialContext)` (or `parent.DialContext(nil)` when the guard is off), and pass `forwardproxy.WithUpstreamProxy(parent)`. With no parent, every line is as at base.
- [ ] **Step 4: Run** the Step 2 command, then `GOWORK=off go -C core test -race ./listener/forwardproxy/... ./tlsbridge/...`, and from `cmd/cortex` `GOWORK=off go test -race -tags "$(go -C ../../scripts/profile-tags run . local)" ./...`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(forwardproxy): Send Cortex's own egress through listener.upstream_proxy`.

### Task T7: Stamp attribution in the forward proxy (part D, proxy side)

**Depends on:** T1

**Files:**
- Modify: `core/listener/forwardproxy/server.go` (new `Server.StampAttribution bool` field and option; `serveOutbound` before `client.Do(r)` at 861)
- Modify: `cmd/cortex/main.go:1171` (pass the option from `cfg.Listener.StampAttribution`)
- Test: `core/listener/forwardproxy/stamp_test.go` (new)

**Interfaces:**
- Produces: `func forwardproxy.WithStampAttribution(on bool) forwardproxy.Option`, `func stampAttribution(h http.Header, pctx *pipeline.Context)` (unexported).

- [ ] **Step 1: Write failing tests.** `TestStamp_SetsFourHeaders`: with the option on, a recorded request with session `s1`, proc `p`, client name `claude-code` and parent `par` arrives at the origin with `X-Cortex-Session: s1`, `X-Cortex-Proc: p`, `X-Cortex-Agent: claude-code`, `X-Cortex-Chain-Session: par`. `TestStamp_OmitsEmptyAndDefault`: session `default` gives no `X-Cortex-Session`. Empty values give no header. `TestStamp_ResendCarriesStamp`: the resend path (`server.go:1377`) carries the same headers. `TestStamp_HopNotStamped`: with a praxis hop set, the hop request carries no `X-Cortex-Session` (it carries `X-Cortex-Attribution` as before).
  - **Laptop regression test 2** `TestLaptop_NoStampWhenUnset`: option off, a client sends `X-Cortex-Session: forged`, the origin sees no `X-Cortex-*` header.
- [ ] **Step 2: Run** `GOWORK=off go -C core test ./listener/forwardproxy/ -run 'Stamp_|NoStampWhenUnset'`. Expected: FAIL.
- [ ] **Step 3: Implement.** `if s.StampAttribution { stampAttribution(r.Header, pctx) }` immediately before `client.Do(r)` at line 861, after the `hopDo` branch. Values: `pctx.OutboundSessionID` (skip "" and `session.DefaultSessionID`), `pctx.AttributedProc()`, `pctx.ClientInfo().Name`, `pctx.ParentSession()`. Use the constants in `core/attribution/wire.go`.
- [ ] **Step 4: Run, see PASS,** then `GOWORK=off go -C core test -race ./listener/forwardproxy/...`.
- [ ] **Step 5: Commit** `feat(forwardproxy): Stamp attribution headers for a recorder behind the proxy`.

### Task T8: `cortex-extproc` image (part F)

**Depends on:** none

**Files:**
- Create: `cmd/cortex-envoy/Dockerfile.extproc`
- Modify: `.github/workflows/build.yaml` (matrix after `authbridge-envoy` at 60-62; "Resolve build args" case at 190)

- [ ] **Step 1: Write the Dockerfile** per Decision 17. Header comment: "cortex-envoy alone, for a platform that runs its own Envoy. No Envoy, no shell."
- [ ] **Step 2: Add the matrix entry** `name: cortex-extproc`, `context: .`, `dockerfile: cmd/cortex-envoy/Dockerfile.extproc`, with a comment. Change the case label at 190 to `authbridge-envoy|cortex-extproc)`. Multi-arch follows from the job's existing platforms setting.
- [ ] **Step 3: Verify the build step locally:** `GOWORK=off CGO_ENABLED=0 GOOS=linux go -C cmd/cortex-envoy build -tags "$(go -C scripts/profile-tags run . envoy)" -o /dev/null .` Expected: exit 0. If `docker` or `podman` is present, also run `docker build -f cmd/cortex-envoy/Dockerfile.extproc --build-arg GO_BUILD_TAGS="$(go -C scripts/profile-tags run . envoy)" .`. If not, say in the PR body that CI builds the image on the PR (amd64 on a PR, multi-arch on main).
- [ ] **Step 4: Commit** `ci: Add the cortex-extproc image`.

### Task T9: Golden for `--write-config` and `/config` (laptop regression test 3)

**Depends on:** none

**Files:**
- Create: `cmd/cortex/local_golden_test.go`
- Create: `cmd/cortex/testdata/local-config.yaml.golden`, `cmd/cortex/testdata/local-config.json.golden`

- [ ] **Step 1: Write** `TestLocalConfig_WriteConfigGolden` and `TestLocalConfig_ConfigDocGolden` per Decision 18. Use the existing `updateGolden` flag (`cmd/cortex/gateway_test.go:17`). The YAML test calls `writeLocalConfig(t.TempDir(), "/golden/ca", true)` and compares the file bytes with the golden. The written body is `builtinConfigYAML(caDir)` and does not contain `cortexDir` (`cmd/cortex/local.go:414-460`), so compare the bytes with no path rewrite. The JSON test loads the written file and renders `/config` as Decision 18 says.
- [ ] **Step 2: Make the goldens at base** (Decision 18): `git worktree add /tmp/golden-2214 73079e2352692d645705827aad4bb248e7beb6aa`, copy the test file in, run `GOWORK=off go -C /tmp/golden-2214/cmd/cortex test -tags "$(go -C /tmp/golden-2214/scripts/profile-tags run . local)" -run LocalConfig_ -update .`, copy `testdata/local-config.*.golden` back, `git worktree remove /tmp/golden-2214`.
- [ ] **Step 3: Run** without `-update` on the branch. Expected: PASS.
- [ ] **Step 4: Commit** `test(cortex): Pin the local config and /config document with goldens`.

### Task T10: Docs

**Depends on:** none

**Files:**
- Modify: `docs/framework-architecture.md` (listener section)
- Modify: `docs/session-api.md` (`id_headers` text, archive text, event schema near line 1122)
- Modify: `docs/laptop-service.md` (archive section)
- Modify: `.github/CLAUDE.md` (image table at 32-36, the `build.yaml` row at 12 says "six images": make it seven)
- Modify: `cmd/README.md` (binaries/images)

Write every fact below. Do not add facts that this plan does not state.

- [ ] **Step 1: `docs/framework-architecture.md`, listener section:** add four fields.
  - `upstream_proxy` (string, default empty = off, restart-only): an `http://host:port` URL. Plain and bridged requests, CONNECT tunnels and the TLS bridge's origin probe go through it. It is explicit, never read from `HTTPS_PROXY`, because on a laptop `HTTPS_PROXY` points at Cortex itself. Bypass: `NO_PROXY`, else `no_proxy`, read once at startup with `golang.org/x/net/http/httpproxy` rules. Loopback and `localhost` are never proxied. Refused with `mtls`. With `egress_guard` on, the guard does not judge the dial to the parent, and keeps judging every direct dial. `egress_allow_hosts` still applies. The bridge's probe adds one `HEAD https://host/` per new host at the parent. The transparent listener does not use the parent.
  - `stamp_attribution` (bool, default false, restart-only): the forward proxy sets `X-Cortex-Session` (not when empty or `default`), `X-Cortex-Proc`, `X-Cortex-Agent`, `X-Cortex-Chain-Session` on plain and bridged requests. Not on the praxis hop (it sends `X-Cortex-Attribution`). An opaque CONNECT tunnel cannot carry a header, so its traffic stays unattributed downstream. Hosts in `tlsbridge` passthrough (`DefaultPassthroughHosts`: GitHub, the Go module proxy, package registries) are tunnelled, so to stamp them set `tls_bridge.passthrough_hosts: []` and make the tools trust Cortex's CA (`SSL_CERT_FILE`, `GIT_SSL_CAINFO`, `NODE_EXTRA_CA_CERTS`). Trust rule: a stamp is a claim, any process in the VM can write it, it names a session only and never sets the identity. The client's own `X-Cortex-*` headers are always removed.
  - `ext_proc_outbound_only` (bool, default false, restart-only): every `ext_proc` request runs the outbound pipeline, `x-authbridge-direction` is not read and is removed from the upstream request. Refused together with a non-empty `pipeline.inbound`. Use it for an egress gateway that the agent cannot bypass.
  - `ext_proc_identity_header` (string, default empty = off, restart-only): on the outbound path, a value of at most 128 bytes in `[A-Za-z0-9._:@-]` sets the requester (`identity.subject`). The header is removed from the upstream request. It never overwrites an identity that is already set. Trust: set it only when an authorizer before `ext_proc` (Envoy `ext_authz`, header set with `OVERWRITE_IF_EXISTS_OR_ADD`) always overwrites or removes the client's copy. Cortex cannot check who set it.
- [ ] **Step 2: `docs/session-api.md`:** (a) where `id_headers` is described: the `ext_proc` listener reads only an explicit list, because an A2A sidecar without a list must keep outbound calls in the inbound session that IBAC reads. With a list, the request and response rows file under the session the request named, else the active session, else `default`, and the `X-Cortex-*` headers are removed before upstream. (b) Stamps at the recorder: list `x-cortex-session` first in `id_headers`. A value over 128 bytes or outside `[A-Za-z0-9._:@-]` is ignored and counted in `ext_proc.stamp_rejected` on `/stats`. New sessions from stamps are capped at `session.stamp_max_new_per_minute` (default 30) per `ext_proc` listener, over the cap the row files as unstamped and `ext_proc.stamp_sessions_capped` grows. (c) Event schema: `stamped` (bool, omitted when false), true on a row that `X-Cortex-Session` named. A deployment whose VM Cortex stamps can see rows without it, which means the VM Cortex was stopped or bypassed. It is a signal, never a decision. (d) Archive: `cortex-envoy` keeps an archive only when `session.archive.dir` is set (and `enabled` is not `false`). It serves `?archived=true` and `?raw=1`. It does no usage replay and no claim restore.
- [ ] **Step 3: `docs/laptop-service.md`, archive section:** one sentence: a sidecar (`cortex-envoy`) keeps an archive only when `session.archive.dir` is set. The laptop archive does not change.
- [ ] **Step 4: `.github/CLAUDE.md` and `cmd/README.md`:** add `cortex-extproc` | `cmd/cortex-envoy/Dockerfile.extproc` | cortex-envoy alone (ext_proc, `envoy` profile), distroless static, no Envoy and no shell, for a platform that runs its own Envoy. Published as `ghcr.io/rossoctl/cortex/cortex-extproc`. The name follows the product because no other repository selects it by name yet. `authbridge-envoy` is unchanged.
- [ ] **Step 5: Run** `pre-commit run check-doc-links --all-files`. Expected: PASS.
- [ ] **Step 6: Commit** `docs: Describe the egress-proxy and multi-session ext_proc fields`.

---

## PRs

Total estimate: about 3,230 counted lines, over the 2,000 limit, so two PRs. PR 2 stacks on PR 1, because its docs task names fields from PR 1's code and its `cmd/cortex` wiring needs T1's config fields.

| PR | Title | Parent | Tasks | estLines |
|---|---|---|---|---|
| P1 | `Feat: Sessions by header, requester, stamps and archive in ext_proc` | "" | T1 (250), T2 (60), T3 (700), T4 (500), T5 (200), T9 (90; goldens are test data that `-update` writes and do not count) | 1800 |
| P2 | `Feat: Parent proxy and attribution stamps in the forward proxy, cortex-extproc image` | P1 | T6a (420), T6b (480), T7 (220), T8 (60), T10 (250) | 1430 |

## Gate

From the worktree root. On the base commit, the format and vet steps (`gofmt -l`, `go -C core vet`, `go -C cmd/cortex vet -tags "$L"`, `go -C cmd/cortex-envoy vet -tags "$E"`) were run once on 2026-12-02 and pass with no change to how they are called.

```sh
export GOWORK=off && test -z "$(gofmt -l core cmd/cortex cmd/cortex-envoy)" && go -C core vet ./... && go -C core test -race -timeout 15m ./... && L=$(go -C scripts/profile-tags run . local) && go -C cmd/cortex vet -tags "$L" ./... && go -C cmd/cortex test -race -timeout 10m -tags "$L" ./... && E=$(go -C scripts/profile-tags run . envoy) && go -C cmd/cortex-envoy vet -tags "$E" ./... && go -C cmd/cortex-envoy test -race -timeout 10m -tags "$E" ./... && CGO_ENABLED=0 GOOS=linux go -C cmd/cortex-envoy build -tags "$E" -o /dev/null . && scripts/dev/go-test-shards.sh -race cmd/agentop && scripts/dev/go-test-shards.sh -race cmd/agentop/tui && go -C cmd/agentop test -race -timeout 5m $(go -C cmd/agentop list ./... | grep -v -e '/cmd/agentop$' -e '/cmd/agentop/tui$') && go -C core mod tidy -diff && go -C cmd/cortex mod tidy -diff && go -C cmd/cortex-envoy mod tidy -diff && go -C cmd/agentop mod tidy -diff && pre-commit run --from-ref 73079e2352692d645705827aad4bb248e7beb6aa --to-ref HEAD
```

## For a human after review

These need a live DAM install with credentials, so no automated run does them. They need P1 and P2 merged (or both branches deployed).

1. On a local DAM install, run `cortex-envoy` (image `cortex-extproc`, or the binary) as DAM's `ext_proc` with `session.id_headers: [x-cortex-session, x-platform-session]`, `listener.ext_proc_outbound_only: true`, `listener.ext_proc_identity_header: <the ext_authz header>`, and `session.archive.dir` on a volume. Check that gateway sessions match DAM's session ids.
2. Restart the gateway pod. Check that `GET /v1/sessions?archived=true` on the session API still lists the sessions from before the restart.
3. In the agent VM, run `cortex` with `listener.upstream_proxy: http://<gateway>:<port>` and `listener.stamp_attribution: true`. Check that the VM Cortex reaches DAM's harness API through the gateway, that a bridged `curl` and `git ls-remote` file under the DAM session at the gateway, and that the rows have `stamped: true`.
4. Remove the Lua step that strips `x-authbridge-direction` from DAM's Envoy config, and check that `x-authbridge-direction: inbound` from the agent still runs the outbound pipeline.
5. Update the checklist of issue #2214 and epic #2217 with the PR numbers of P1 and P2 (`gh issue edit`). This needs P1 and P2 open. It posts outside the repository, so no task does it.
