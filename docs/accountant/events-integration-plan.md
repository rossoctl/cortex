# Events integration plan (Cortex)

Plan for wiring `accountant/events` (accountant's `docs/events/events.md`, Phase 2 of
`docs/events/implementation-plan.md` on accountant's `main`) into Cortex. Not started; nothing
here is committed behavior.

Companion doc: context-guru's own `docs/accountant/events-integration-plan.md` (context-guru
PR #1619) scopes the same accountant Phase onto the context-guru proxy. The two hosts embed the
same context-guru engine but wire it very differently — this doc does not assume anything from
that one applies here unchanged, and calls out where it does.

## The "blocked on accountant import" premise no longer holds

Accountant's plan says Phase 2 is "blocked on `cortex-wiring.md` landing + accountant import".
As of this writing, Cortex's `main` already imports `accountant` directly: `core/go.mod` lists
`github.com/rossoctl/accountant v0.16.0` (not indirect, through context-guru, as
`docs/cortex-wiring.md`'s own migration table still says), and `core/plugins/contextguru/plugin.go`
and `ping.go` already report context operations and keep-alive pings through it (what
`cortex-wiring.md` §W9 calls "step 7" — its table still marks that "Not started", which is stale;
not corrected here, since keeping that table current is its own separate problem). So nothing
below is blocked on the accountant import; it can start now.

## Pre-existing assets this plan reuses

- **OTel deps**: `core/go.mod` already has `go.opentelemetry.io/otel` v1.47.0, `/sdk`, `/metric`,
  `/sdk/metric`, `otlpmetric/otlpmetrichttp`, `otlptrace/otlptracegrpc`, `/trace`; `/otel/log` is
  indirect. The OTLP/HTTP **logs** exporter submodule (`otlploghttp`) is likely the only new
  dependency needed.
- **A working OTLP/HTTP provider template**: `core/accounting/push/push.go`'s `Start` builds a
  `MeterProvider` against `cfg.URL + "/v1/metrics"` with resource attributes
  `service.instance.id`/`service.version`/`service.name`, a bearer token, and returns a
  `Start/Shutdown`-shaped pair; `noop` when disabled or unconfigured. A `LoggerProvider` builder
  for events can mirror this closely (periodic reader → OTLP/HTTP log exporter instead of metric
  exporter).
- **A persisted `service.instance.id` already exists, but only on a local install**:
  `push.MachineID(path)` (`core/accounting/push/push.go:240`) makes a random id once,
  hex-encoded, and keeps it on disk at `cmd/cortex/accounting.go`'s `machineIDFile`
  ("machine-id", under `~/.cortex`). In a cluster, `startMetricsPush` passes `""`, and
  `MachineID("")` **returns a new id on every call** (its own doc comment says so) — so a second,
  independent `MachineID("")` call from the events builder would mint a *different* id than the
  one `push.Start` already used for the metrics push, breaking "one process, one id" in cluster
  mode. The fix is to resolve the id **once**, in `cmd/cortex`, and pass that string value to both
  `push.Start` and the events builder — which means changing `push.Start` to accept the id value
  instead of deriving it itself from a path. On a local install this is persisted as today; in a
  cluster it stays per-process (no persistence there), unless a later item adds one.
- **Most of the timing points already exist**, on `pipeline.Context` (`core/pipeline/context.go`):
  `StartedAt` (t0: when the listener constructed the context), `UpstreamSentAt` (forward: when
  the request was first handed to the upstream), `ResponseHeadersAt` (first-byte/TTFB: when the
  upstream's response headers arrived). `pipeline.go`'s `Duration` derivation and `outcome.go`'s
  `Duration` field already consume these for `SessionEvent`. This is a smaller build than
  context-guru's proxy, which has none of these as a dedicated struct.
- **Config precedent**: `core/config/accounting.go`'s `MetricsPushConfig` (`Enabled`, `URL`,
  `Token`, `Interval`, a `Resolve(env)` with `METRICS_PUSH_*` overrides) is the pattern a new
  `EventsConfig` should follow, including its own env-var family and its `NOT HOT-RELOADABLE`
  rule (`reloader.validateReloadable`).
- **Top-level wiring precedent**: `cmd/cortex/accounting.go`'s `startMetricsPush`/
  `cmd/cortex/main.go`'s `stopMetricsPush` (around line 585-636, 1509) is where the metrics
  push's provider is built and its shutdown hooked into the process. A new
  `startEventsExport`/`stopEventsExport` pair, built and torn down the same way, is the top-level
  home for the `events.Emitter` — not inside the context-guru plugin, which only *feeds* it.

## What's missing

- **First-token timing** (the first streamed content delta, as opposed to `ResponseHeadersAt`'s
  response-headers arrival) has no existing point on `pipeline.Context`. This is the one real gap
  — smaller than context-guru's proxy, which is missing forward/connect/first-token/first-byte
  all at once.
- **"Connect"** (TCP/TLS connect time to the upstream) — not found on `pipeline.Context` either;
  may not exist as a distinct point in the listener today.
- **Per-thread memory of previous `t0`/response end** (for the §6.4 gap fields) — not found; would
  need to be added, scoped per thread key the same way `core/plugins/contextguru/thread.go`'s
  `thread.Tracker` already is.

## Sub-plan A — config, LoggerProvider/Emitter scaffold, shutdown hook

- [ ] `core/config/accounting.go` (or a new `core/config/events.go`): add `EventsConfig` —
      `Enabled`, `URL`, `Token`, `HashKeyFile`, `HashKeyID` — mirroring `MetricsPushConfig`'s
      shape, its own `EVENTS_*` env family, and the not-hot-reloadable rule.
- [ ] A new package (name TBD, avoid colliding with `accountant/events`) builds the
      `LoggerProvider` + OTLP/HTTP logs exporter + `events.NewProducer`/`ResourceAttributes`,
      mirroring `core/accounting/push/push.go`'s `Start`/`Shutdown` shape. Takes the process's
      single `service.instance.id` value as a parameter (resolved once in `cmd/cortex`, see the
      "persisted `service.instance.id`" item above), not a path to derive it from again. No-op
      when disabled or unconfigured, same as `push.Start`.
- [ ] `cmd/cortex/accounting.go`/`main.go`: resolve the machine id once (`push.MachineID(idPath)`),
      pass it to both `push.Start` (changed to take the id instead of a path) and the new events
      builder; add `startEventsExport`/`stopEventsExport` beside `startMetricsPush`/
      `stopMetricsPush`, construct the `events.Emitter`, hook its `Close` into the same shutdown
      sequence (`defer stopMetricsPush(...)`'s neighbor).

## Sub-plan B — timing points (smaller than context-guru's; most of the points exist)

- [x] First-token capture point added. `pipeline.Context.FirstTokenAt` is a new sibling of
      `StartedAt`/`UpstreamSentAt`/`ResponseHeadersAt`, set once by `Context.MarkFirstToken`
      (first write wins). `inference-parser`'s `OnResponseFrame` calls it on its first
      non-terminal frame — the first streamed content delta, which no listener can see because it
      relays SSE frames without parsing them. With `UpstreamSentAt` it gives §6.4
      `time.first_token_ms`.
- [x] "Connect" (TCP/TLS) timestamp: **investigated, not available, left out of this PR.** No
      listener captures a dial/handshake timestamp. The forward proxy dials through
      `mtlsDialFunc.DialContext` and the reverse proxy through `httputil.ReverseProxy`'s transport;
      neither wires `httptrace.ClientTrace`. extproc cannot provide it at all — Envoy owns the dial.
      Adding it means wiring `httptrace` (`ConnectStart`/`ConnectDone`, `TLSHandshakeStart`/`Done`)
      into two of the three listeners, writing to `pctx` from a trace callback that runs on another
      goroutine. `time.connect_ms` is optional and "absent when a pooled connection was used"
      (§6.4), so leaving it absent is well-defined. Scope it as its own change if a connect figure
      is wanted.
- [x] Per-thread memory of the previous request's `t0`/response end added, host-level on the
      accounting `Host` (`core/accounting/threadtiming.go`), keyed by `(session, thread)` and
      bounded the same way as `threadBilling`. It is host-level, not in
      `core/plugins/contextguru` (engine-specific), because timing is a host concern. `Compute`
      records this request's timing and freezes the thread's previous timing on `pctx`;
      `accounting.PreviousThreadTiming(pctx)` is the read seam for Sub-plan C. NB: the §6.4 gap
      fields are NOT sent on the wire — the events `requests` view computes them downstream from
      each request's own `at` + `time.total_ms` — so this store is the host-side seam the plan
      asked for, not a wire requirement.

## Sub-plan C — HostFacts fill, Ping

`events.HostFacts` is mostly host-level, not engine-level: `Identity`, `Route`, `Timing`,
`Response`, `Limits`, `Structure*`, `ToolDecls`, `Cost`, `Cache`, `Plugins`. Only its `CG`
sub-group (and `ConfigJSON`) comes from the context-guru engine, and a nil `CG` is documented as
"the host has no engine". So this needs two separate items, not one:

- [ ] **The host-level emit site.** `Emitter.Request(events.Request{...})` is not called
      anywhere yet. It needs the `Result` from the accounting host's own `Compute`
      (`core/accounting/host.go`'s `(h *Host) Compute(pctx *pipeline.Context)
      (accountant.Result, bool)`) and the `SessionEvent` already built in
      `core/listener/internal/sessionevent`: identity/request hashes, client, route, timing,
      response, inference, tokens (accountant's §10 mapping table) and `plugins` from
      `Invocations`. This call site covers every request, including one that never reaches the
      context-guru plugin (plugin disabled, a non-inference route, or denied before it) — without
      it, such a request gets no event at all.
- [ ] **The `CG` sub-group fill**, from the facts already available at
      `core/plugins/contextguru/plugin.go`'s `OnRequest`/`reportResult` (`res apply.Result`,
      `res.Trace`, the ops it already reports via `pctx.ReportOps`) — the exact site the existing
      accounting wiring (step 7 of `cortex-wiring.md` §W9) already uses for
      `accountant.Operation`s. Same Cortex-test caveat as context-guru's plan: if this mapping
      would otherwise be duplicated by another host embedding the same context-guru engine, it
      belongs in a library package, not here; state the reason if it stays in
      `core/plugins/contextguru`.
- [ ] Emit `events.Ping` from `core/plugins/contextguru/ping.go`'s `pingEmitter.KeepAlivePing`,
      beside the existing `e.acct.Ping(...)` call it already makes — same `KeepAliveReport`, same
      session/client/host/thread values already assembled there.
- [ ] No `events.Signal`: Cortex has no client-signal route today (confirmed, matches the
      existing accountant plan text).

## Sub-plan D — Names allowlist and extras

- [ ] Cortex's `core/plugins/contextguru` plugin embeds the **same** `github.com/rossoctl/
      context-guru` engine packages (`cgcomponents`, `keepalive`, `cgconfig`) that the
      context-guru proxy does. The component/preset/builtin-tool names allowlist is therefore
      the same list in both hosts — worth building it once, as a shared helper in the
      `context-guru` repo itself (e.g. `components.Names()`/`config.PresetNames()`, if not already
      suitable for direct reuse) rather than assembling it independently a second time here. Only
      Cortex-specific pieces (its own plugin reasons, `pluginName = "context-guru"` itself as an
      operator/component name in *Cortex's* sense) are genuinely new here.
- [x] §6.12 extras: `x.thread_kind` (context-guru#1916, main/agent/prefix). Both hosts declare it
      with `cgevents.ThreadKindExtra()` (`core/plugins/all.ContextGuruEventOptions`,
      `core/accounting/eventsexport.Start`'s `extraOpts`). Cortex cannot classify its own subagent
      ids with `cgevents.ThreadKind` directly (a Cortex subagent id has no `a:` prefix), so it sets
      the value itself, from `pctx.AccountingThread()`/`pctx.Subagent()`
      (`core/plugins/internal/threadkind`). The `booked.*` extras question (accountant's open
      question 7) is still open and unrelated to this one.

## Host calls (context-guru#1844, Phase 3b)

- [x] Keep-alive pings go out as `accountant.call` with reason `keepalive`
      (`eventsexport.EmitterOptions`, `events.WithKeepAliveCalls`).
- [x] `acct.ops[].applied_call`: `core/plugins/contextguru` computes `accrec.AppliedCalls` and
      stashes it (`accounting.SetAppliedCalls`), and `inferenceparser` reads it into
      `HostFacts.Ops.AppliedCalls`.
- [x] One booking path (`core/plugins/contextguru/callbooking.go`). Cortex's own model (`cgModel`)
      writes each call to the cheapmodel sink (`cheapmodel.BeginCall`, `Call.End`), and the plugin
      books every engine call from `Report.Calls`:
      - inline calls: `accrec.CallOps` spend ops before Compute, and `HostFacts.Ops.Calls`;
      - late calls: when the call's record is written (`components.WithCallRecordHook`), a
        detached spend (`accrec.LateSpendOps`, `accounting.Host.LateOps`) and its event
        (`accrec.LateCall`). A late call that no hook booked gets its detached spend at the
        OnFinish of the request that takes its record (`finishRunCalls`).
      - events come from two places only: the hook, and `accrec.RunCalls(run, in)` at request
        end (the inline calls, and the late calls that no hook sent).
      - the rewrite that applied a call's result is named `cg:applied:<ChangeID>`
        (`accrec.NameAppliedOps`, in `reportOps`), for `acct.ops[].applied_call`.
      The transport no longer books a `cheapmodel.complete` or `keepalive.ping` call
      (`meteredDispatcher`), and the #2585 billed-elsewhere callback is gone.

## Suggested PR split

Same shape as context-guru's plan: roughly one PR per sub-plan (A-D), A first (smallest,
self-contained, no behavior change), B second (the one real new-instrumentation item — smaller
than context-guru's because most timing points already exist), C third (depends on A's `Emitter`
existing), D any time after A.

## Open items

- `cortex-wiring.md`'s §W9 migration table is stale (see above) — flagged, not fixed here, per
  the decision to leave that document's upkeep as a separate problem.
- Whether the shared Names-building helper (Sub-plan D) is worth adding to the `context-guru`
  repo itself, versus duplicating a smaller version in each host, is a judgment call for whoever
  picks up Sub-plan D — not resolved here.
