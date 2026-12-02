# ext_proc full-duplex body mode Implementation Plan (#2216)

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Let the `ext_proc` listener read request and response bodies over 1 MiB when Envoy runs it in `FULL_DUPLEX_STREAMED` mode, so Envoy's buffer limit does not apply.

**Architecture:** A new restart-only setting `listener.ext_proc_body_mode` (`buffered` | `full_duplex`). In `full_duplex`, the listener holds the header reply, collects the body chunks up to `listener.ext_proc_max_body_bytes`, then calls the existing buffered handlers once with the whole body. It then sends the header reply, the body as `StreamedBodyResponse` chunks of 64 KiB or less, and the trailers reply, in that order. `buffered` (and unset) keeps today's code path exactly.

**Tech Stack:** Go, `github.com/envoyproxy/go-control-plane/envoy v1.40.0` (has `StreamedBodyResponse` and `BodyMutation_StreamedResponse`).

**Spec:** GitHub issue rossoctl/cortex#2216 (body copied into the decisions below).

## Global Constraints

- Config: YAML/JSON key `ext_proc_body_mode`, values `buffered` and `full_duplex`, default `buffered` (empty string means `buffered`), `omitempty`. Any other value is refused at startup.
- Config: YAML/JSON key `ext_proc_max_body_bytes`, type `int`, `omitempty`, default 32 MiB (`32 << 20`, the forward proxy's `maxRequestBodySize`).
- Both fields are restart-only. The reloader already refuses any `ListenerConfig` change (`reflect.DeepEqual` in `core/reloader/reloader.go`). Add the fields to the restart-only test only.
- Laptop mode must not change: with the fields unset, `cortex --local --write-config` and `/config` stay byte-identical (`omitempty`, pinned by `TestNewFieldsOmitEmpty`).
- `buffered`: every existing test in `core/listener/extproc` passes unchanged, and the `mode_override` replies stay.
- `full_duplex`: send no `ModeOverride` in any reply ("Mode override is not supported if the body send mode is `FULL_DUPLEX_STREAMED`").
- Streamed body chunks are 64 KiB (`64 << 10`) or less.
- Log with `log/slog`. Run `GOWORK=off go vet ./...` and `gofmt -l <path>` in `core` and `cmd/cortex-envoy`.
- Sign off commits (`git commit -s`). End commit messages with `Assisted-By: Claude (Anthropic AI) <noreply@anthropic.com>`.

## Decisions (made here, with the reason)

1. **Hold the header reply until the body is whole.** Envoy permits it ("The server may also choose to buffer the entire message, including the headers ... before sending back any response"). Reason: the header mutations the pipeline makes after it reads the body (token exchange's `Authorization`, `Content-Length` after a rewrite, the removal of `x-authbridge-direction` and the strip list) must go into the `HeadersResponse`, because in this mode "header processing completes before body mutation comes back".
2. **Reuse the buffered handlers.** At body end, call `handleInboundBody` / `handleOutboundBody` (request) and `handleResponseBody(..., endOfStream=true)` (response) with the whole body. Then convert their `BodyResponse` into a `HeadersResponse` plus streamed chunks. Reason: one pipeline path, so plugins, session rows, rejections and SkipHosts behave as in `buffered`.
3. **SSE is assembled like any other body.** The whole SSE body goes to `handleResponseBody` once, which runs today's `sseframe` dispatch. Reason: the issue says "fed from the assembled chunks", and `buffered` mode holds SSE in Envoy until the end today, so the client sees no change.
4. **When the pipeline does not need the body, echo each chunk at once.** For a request the request phase already ran at the headers, and for a response the response phase already ran at the headers (or `pctx == nil`, a skipped host or a rejected request). Each body chunk goes back at once as a `StreamedBodyResponse` with the same bytes and the same `end_of_stream`. Reason: in `FULL_DUPLEX_STREAMED` Envoy sends the body to the server always, and the server must answer it.
5. **Trailers.** Answer `RequestTrailers` with `ProcessingResponse_RequestTrailers{RequestTrailers: &TrailersResponse{}}` and `ResponseTrailers` with `ProcessingResponse_ResponseTrailers{...}`. When trailers end a body that is being collected, the trailers message is the body end: run the handler, send header reply, chunks (last chunk `end_of_stream: false`), then the trailers reply. When the last body chunk has `end_of_stream: true`, the last sent chunk has `end_of_stream: true`. Reason: keep the headers-body-trailers order and mirror what Envoy sent.
6. **Request over the cap.** When the collected bytes plus a new chunk exceed the cap, send `immediateResponse(413, "request body too large")` at once, run no pipeline, and ignore (send nothing for) every later message of that request phase. Record two session rows, as `forwardproxy.recordUnbufferedRequest` does: a request row (`sessionevent.Request`) and a response row (`sessionevent.Response(pctx, dir, 413, &pipeline.EventError{Kind: "proxy_error", Message: fmt.Sprintf("request body over the %d-byte buffer limit", cap)})`). Append them without the "has a parser extension" gate, under `inboundSessionID(pctx)` for inbound and under the session that `prepareOutbound` resolves (through `attribution.FiledSession`) for outbound. A SkipHosts host gets the 413 and no rows. The `pctx` stays local, so the `Process` defer does not run `RunFinish` for it. Reason: the pipeline never ran, so there is no chain to finish; this is the same rule as the forward proxy.
7. **Response over the cap.** Send the held `HeadersResponse` (from `handleResponseHeaders`, with no `ModeOverride`), then every held byte in chunks, then echo the rest of the chunks at once. Run no `RunResponse` and no frame dispatch. Set `pctx.ResponseBody = nil`. Count every byte in `pctx.ResponseBytes`. At body end (or at stream end, in the `Process` defer), record the response row once through `recordResponseSession` with `Truncated: true`. Reason: the issue says "passes through unread and is recorded with `truncated: true`".
8. **`Truncated` is a new `model.SessionEvent` field.** Wire key `truncated`, `omitempty`, through `sessionEventWire` (the type has a custom `MarshalJSON`). No field of that name exists today. Reason: the issue names `truncated: true` on the row.
9. **`appendBoundedBody` takes the limit.** Today it caps at `maxBodySize` (1 MiB), which would cut a 5 MiB assembled response. New signature `appendBoundedBody(dst, src []byte, limit int) []byte`. Buffered callers pass `maxBodySize`; `handleResponseBody` passes `s.bodyLimit()`, which is `maxBodySize` in buffered mode and the full-duplex cap in full-duplex mode. `carrySSETail` and the `sseframe` reader keep `maxBodySize` (one frame's worth).
10. **`ext_proc_max_body_bytes` set without `full_duplex` is refused.** Reason: a field that does nothing is a config mistake, and config mistakes stay config errors. A negative value is refused too.
11. **Torn stream during collection.** If the stream ends before body end while a response is being collected (not over the cap), the `Process` defer sets `pctx.ResponseBody` to the collected bytes before its flush runs, so the non-SSE terminal frame gets the body that arrived. A request that never completed has no `pctx` and records nothing (as in buffered mode when Envoy never sends the body).

## Review Focus

1. A body whose size is exactly a multiple of 64 KiB, and an empty body with `end_of_stream: true`: every chunk is 64 KiB or less, no empty extra chunk, and exactly one chunk carries `end_of_stream: true`. Test: `TestFullDuplex_ChunkBoundaries` (T3).
2. A request whose pipeline does not need the body (`NeedsBody()` false) in `full_duplex`: the headers reply goes at once and each body chunk is echoed. Test: `TestFullDuplex_EchoWhenNoBodyNeeded` (T3).
3. A body that ends with trailers: order is headers reply, chunks (last `end_of_stream: false`), trailers reply. Test: `TestFullDuplex_TrailersEndTheBody` (T3).
4. A plugin rejects at body end: only the `ImmediateResponse` goes out, no held header reply. Test: `TestFullDuplex_RejectSendsOnlyImmediate` (T3).
5. A response rewrite of a different length: the header reply sets `content-length` to the new length and removes `content-encoding`. Covered in `TestFullDuplex_ResponseRewrite` (T3).

---

## PRs

One PR. The total estimate is about 1,150 counted lines, under the 2,000 limit.

| PR | Title | Parent | Tasks | estLines |
|---|---|---|---|---|
| P1 | `Feat: Let ext_proc read bodies over 1 MiB in full-duplex mode` | "" | T1, T2, T3, T4, T5 | 1150 |

---

### Task T1: Config fields and validation

Depends on: none. Estimate: 120 lines.

**Files:**
- Modify: `core/config/config.go` (after `ExtProcIdentityHeader` in `ListenerConfig`)
- Modify: `core/config/validate.go` (`validateEgressFields`)
- Test: `core/config/validate_gateway_test.go`, `core/reloader/reloader_restart_fields_test.go`

**Interfaces:**
- Produces: `ListenerConfig.ExtProcBodyMode string` (`yaml:"ext_proc_body_mode,omitempty" json:"ext_proc_body_mode,omitempty"`), `ListenerConfig.ExtProcMaxBodyBytes int` (`yaml:"ext_proc_max_body_bytes,omitempty" json:"ext_proc_max_body_bytes,omitempty"`), constants `config.ExtProcBodyModeBuffered = "buffered"`, `config.ExtProcBodyModeFullDuplex = "full_duplex"`.

- [ ] **Step 1: Write the failing tests** in `validate_gateway_test.go`:
  - `TestExtProcBodyMode_Values`: `""`, `"buffered"`, `"full_duplex"` pass `validateEgressFields`; `"streamed"` fails with an error that contains `listener.ext_proc_body_mode`.
  - `TestExtProcMaxBodyBytes_NeedsFullDuplex`: `ExtProcMaxBodyBytes: 1 << 20` with mode `""` or `"buffered"` fails with an error containing `listener.ext_proc_max_body_bytes`; with `"full_duplex"` it passes; `-1` with `"full_duplex"` fails.
  - Add `"ext_proc_body_mode"` and `"ext_proc_max_body_bytes"` to the `keys` list in `TestNewFieldsOmitEmpty`.
  - In `reloader_restart_fields_test.go` add rows `{"ext_proc_body_mode", ... ExtProcBodyMode = "full_duplex", "listener"}` and `{"ext_proc_max_body_bytes", ... ExtProcMaxBodyBytes = 1 << 20, "listener"}`.
- [ ] **Step 2: Run** `GOWORK=off go -C core test ./config/ ./reloader/ -run 'ExtProc|NewFieldsOmitEmpty|RestartOnly'`. Expected: FAIL (fields undefined).
- [ ] **Step 3: Implement.** Add the fields with doc comments (say "Restart-only", the values, the 32 MiB default, and that the max applies only to `full_duplex`). Add the checks to `validateEgressFields`. Error text: `listener.ext_proc_body_mode: %q is not buffered or full_duplex`; `listener.ext_proc_max_body_bytes: applies only with ext_proc_body_mode: full_duplex`; `listener.ext_proc_max_body_bytes: %d must not be negative`.
- [ ] **Step 4: Run** the command from Step 2. Expected: PASS.
- [ ] **Step 5: Commit** `feat(config): add listener.ext_proc_body_mode and ext_proc_max_body_bytes`.

### Task T2: `SessionEvent.Truncated`

Depends on: none. Estimate: 40 lines.

**Files:**
- Modify: `core/model/session.go` (`SessionEvent`, `sessionEventWire`, `MarshalJSON`, `UnmarshalJSON`)
- Modify: `docs/session-api.md` (field list, after the `bytesUp`, `bytesDown` item)
- Test: `core/model/session_wire_test.go`; update any golden file that `core/pipeline/session_golden_test.go` or `core/sessionapi/snapshot_test.go` checks only if they fail (use their update flag).

**Interfaces:**
- Produces: `model.SessionEvent.Truncated bool`, wire key `truncated` (`omitempty`). `pipeline.SessionEvent` is an alias of it, so `ev.Truncated = true` works in listeners.

- [ ] **Step 1: Write the failing test** `TestSessionEvent_TruncatedRoundTrip`: marshal `SessionEvent{Truncated: true}`, assert the JSON contains `"truncated":true`, unmarshal, assert `Truncated == true`; marshal a zero event and assert the JSON has no `truncated` key.
- [ ] **Step 2: Run** `GOWORK=off go -C core test ./model/ -run 'Truncated|Wire'`. Expected: FAIL.
- [ ] **Step 3: Implement.** Doc comment: "Truncated marks a response row whose body went past the listener's body limit, so the listener relayed it without reading it. Plugins did not see it. Set only by the ext_proc listener in full_duplex mode." Add the `docs/session-api.md` item: "- `truncated` — `true` on an `ext_proc` response row (`listener.ext_proc_body_mode: full_duplex`) whose body was over `listener.ext_proc_max_body_bytes`. The body went to the client unread: no plugin saw it, so the row has no parsed usage. `bytesDown` still counts every byte."
- [ ] **Step 4: Run** `GOWORK=off go -C core test ./model/ ./pipeline/ ./sessionapi/`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(model): add SessionEvent.Truncated`.

### Task T3: Full-duplex mode in the ext_proc listener

Depends on: T2. Estimate: 850 lines (about 350 code, 500 tests).

**Files:**
- Create: `core/listener/extproc/fullduplex.go`
- Modify: `core/listener/extproc/server.go` (`Server` fields, `Process` loop, `handleResponseHeaders` `ModeOverride`, `handleResponseBody` limit, `appendBoundedBody`, `recordOutboundResponseSession` / `recordInboundResponseSession` for `Truncated`, the defer for decision 11)
- Test: `core/listener/extproc/fullduplex_test.go` (uses `mockStream`, `makeHeaders` from `server_test.go`, `newStreamedServer` / `splitStreamRequests` from `server_streamedbody_test.go`)

**Interfaces:**
- Consumes: `model.SessionEvent.Truncated` (T2).
- Produces (T4 uses these): `Server.FullDuplex bool` ("runs the full_duplex body mode: no mode_override, bodies assembled from FULL_DUPLEX_STREAMED chunks") and `Server.MaxBodyBytes int` ("the full_duplex body cap; 0 means 32 MiB"). Package constants `defaultFullDuplexMaxBody = 32 << 20`, `streamChunkMax = 64 << 10`.
- Internal: `func (s *Server) bodyLimit() int`; `func streamedChunks(phase bodyPhase, body []byte, endOfStream bool) []*extprocv3.ProcessingResponse` (splits into `BodyResponse{Response: &CommonResponse{BodyMutation: &BodyMutation{Mutation: &BodyMutation_StreamedResponse{StreamedResponse: &StreamedBodyResponse{Body, EndOfStream}}}}}` messages of at most `streamChunkMax` bytes, for the request or response side; an empty body gives one message); `func splitForFullDuplex(resp *extprocv3.ProcessingResponse, phase bodyPhase, original []byte, endOfStream bool) []*extprocv3.ProcessingResponse` (an `ImmediateResponse` returns itself alone; else it moves the `CommonResponse.HeaderMutation` of the body reply into a `HeadersResponse` for the same side, takes the body from `BodyMutation_Body` when set, else `original`, and appends `streamedChunks`); a per-stream `fullDuplexState` struct with the held headers, the direction, the collected bytes, `overCap`/`passThrough` flags for each side.

**Process loop change:** `Process` sends a slice of responses per received message. In buffered mode (`!s.FullDuplex`) the slice holds exactly the one response it sends today, so no buffered test changes. In full-duplex mode, `RequestHeaders`, `RequestBody`, `RequestTrailers`, `ResponseHeaders`, `ResponseBody` and `ResponseTrailers` go to `fullDuplexState` methods that return zero or more responses.

- [ ] **Step 1: Write the failing tests** in `fullduplex_test.go`. Each drives `Server.Process` with a `mockStream` and `FullDuplex: true` unless the name says otherwise:
  - `TestFullDuplex_LargeRequestReachesPipelineOnce`: a probe plugin with `ReadsBody: true` on the outbound pipeline; headers with `content-length` 5 MiB, then a 5 MiB body (`bytes.Repeat`) in 64 KiB `RequestBody` messages, last `EndOfStream: true`. Assert: the plugin ran once and saw `len(pctx.Body) == 5<<20` and the same bytes; the responses are one `RequestHeaders` reply (no `ModeOverride`, removes `x-authbridge-direction`) followed by `StreamedResponse` chunks whose bodies join to the original bytes, each `<= 64<<10`, only the last with `EndOfStream: true`; no response has a `ModeOverride`.
  - `TestFullDuplex_RequestRewriteIsSentBack`: a plugin with `WritesRequestBody: true` calls `pctx.SetBody([]byte("rewritten"))`; assert `pctx.BodyMutated()` is true after the run, the streamed chunks join to `rewritten`, and the headers reply sets `content-length: 9` and removes `content-encoding`.
  - `TestFullDuplex_RequestOverCapIs413`: `MaxBodyBytes: 1 << 20`, 2 MiB in 64 KiB chunks. Assert: the plugin never ran; exactly one `ImmediateResponse` with status 413; no reply to later chunks; the session store has a request row and a response row with `StatusCode 413` and `Error.Kind == "proxy_error"` and the message contains `1048576`.
  - `TestFullDuplex_ResponseOverCapPassesTruncated`: `newStreamedServer`, `MaxBodyBytes: 1 << 20`; a JSON response of 2 MiB in 64 KiB chunks. Assert: the chunks echoed back join to the 2 MiB original; the recorded response row has `Truncated == true` and `BytesDown == 2<<20`; there is exactly one response row.
  - `TestFullDuplex_SSEMatchesBuffered`: run `splitStreamRequests()` content once with `FullDuplex: false` as one `ResponseBody` (`EndOfStream: true`) and once with `FullDuplex: true` with the SSE body cut into 7-byte chunks. Assert the two response rows have the same cost record (`event.Record`: `CostUSD == streamedWholeUSD`, same `Source`) and the same `Inference` token counts.
  - `TestFullDuplex_ChunkBoundaries`: table for `streamedChunks` with body sizes 0, 1, `64<<10`, `128<<10`, `128<<10 + 1`: count of chunks 1, 1, 1, 2, 3; each `<= 64<<10`; only the last carries the given `endOfStream`.
  - `TestFullDuplex_EchoWhenNoBodyNeeded`: a header-only plugin (no `ReadsBody`); assert the `RequestHeaders` reply comes before any body message is read. Define in the test file `type recvCountStream struct{ *mockStream; sentAtRecv []int }` whose `Recv` appends `len(m.responses)` to `sentAtRecv` and then calls `mockStream.Recv`; assert `sentAtRecv[1] == 1` (one reply sent before the first body message is read), and each body chunk gets one streamed echo with the same bytes and `EndOfStream`.
  - `TestFullDuplex_TrailersEndTheBody`: request body chunks with no `EndOfStream`, then a `RequestTrailers` message. Assert the order: headers reply, chunks (last `EndOfStream: false`), `RequestTrailers` reply. Same for the response side.
  - `TestFullDuplex_RejectSendsOnlyImmediate`: a body-reading plugin that rejects with `pipeline.Deny`; assert the only response after the body end is one `ImmediateResponse`, and no `RequestHeaders` reply was sent.
  - `TestFullDuplex_ResponseRewrite`: a `WritesResponseBody` plugin sets a body of a different length; assert the `ResponseHeaders` reply sets `content-length` to the new length and removes `content-encoding`, and the chunks join to the new body.
  - `TestBufferedModeStillOverridesMode`: `FullDuplex: false`; the request-headers reply for a body request has `ModeOverride.RequestBodyMode == BUFFERED`, and the response-headers reply has `ResponseBodyMode == BUFFERED`.
- [ ] **Step 2: Run** `GOWORK=off go -C core test ./listener/extproc/ -run 'FullDuplex|BufferedModeStill'`. Expected: FAIL (fields undefined).
- [ ] **Step 3: Implement** per Decisions 1-7, 9 and 11. In `handleResponseHeaders`, return the deferral reply without `ModeOverride` when `s.FullDuplex`. In full-duplex mode, `RequestHeaders` with `p.NeedsBody() && requestHasBody(headers)` sends nothing: it stores the headers and direction in `fullDuplexState` and returns zero responses (it does not call `requestBodyResponse()`). The held header reply is built at body end by `splitForFullDuplex`. Do not apply the per-message `len(body) > maxBodySize` check of the buffered `RequestBody` case to full-duplex chunks; the only request cap is `s.bodyLimit()` on the collected bytes. Set `ev.Truncated` in both response recorders from a pctx state key `extproc.response-truncated` that the over-cap path sets. Copy chunk bytes into the collect buffer (`append`), because the protobuf message's slice does not outlive the call.
- [ ] **Step 4: Run** `GOWORK=off go -C core test -race ./listener/extproc/ ./listener/parity/...`. Expected: PASS, with every existing test unchanged.
- [ ] **Step 5: Mutation check:** change the chunk cap to `128 << 10` and confirm `TestFullDuplex_ChunkBoundaries` and `TestFullDuplex_LargeRequestReachesPipelineOnce` fail; remove the `Truncated` set and confirm `TestFullDuplex_ResponseOverCapPassesTruncated` fails. Put the code back.
- [ ] **Step 6: Commit** `feat(extproc): assemble FULL_DUPLEX_STREAMED bodies in full_duplex mode`.

### Task T4: Wire the setting in `cortex-envoy`

Depends on: T1, T3. Estimate: 20 lines.

**Files:**
- Modify: `cmd/cortex-envoy/main.go` (the `extproc.Server{...}` literal near line 344)

**Interfaces:**
- Consumes: `cfg.Listener.ExtProcBodyMode`, `cfg.Listener.ExtProcMaxBodyBytes`, `config.ExtProcBodyModeFullDuplex` (T1); `extproc.Server.FullDuplex`, `extproc.Server.MaxBodyBytes` (T3).

- [ ] **Step 1: Implement:** `FullDuplex: cfg.Listener.ExtProcBodyMode == config.ExtProcBodyModeFullDuplex, MaxBodyBytes: cfg.Listener.ExtProcMaxBodyBytes`. When full duplex is on, log once at startup with `slog.Info("ext_proc: full_duplex body mode", "max_body_bytes", ...)`, giving the effective cap (32 MiB when 0).
- [ ] **Step 2: Run** `cd cmd/cortex-envoy && GOWORK=off go vet ./... && GOWORK=off go test ./...`. Expected: PASS.
- [ ] **Step 3: Commit** `feat(cortex-envoy): pass ext_proc_body_mode to the ext_proc listener`.

### Task T5: Platform docs

Depends on: none. Estimate: 120 lines.

**Files:**
- Modify: `docs/framework-architecture.md` (new `####` section after "Reading the requester from a header (`listener.ext_proc_identity_header`)", and one sentence in the paragraph at line 88 that says the listener negotiates `ProcessingMode`)

Write these facts, and no others:

- Section title: `#### Bodies over 1 MiB (`listener.ext_proc_body_mode`)`.
- `listener.ext_proc_body_mode`: a string, `buffered` (default) or `full_duplex`. Restart to apply. Cortex refuses any other value at startup. `buffered` is today's behaviour: Cortex asks Envoy for `BUFFERED` bodies through `mode_override`, and Envoy refuses a body over its buffer limit (a request gets Envoy's 413, a response gets a 500). Envoy's default limit is 1 MiB.
- `full_duplex`: the platform sets `FULL_DUPLEX_STREAMED` in the Envoy filter config, because Envoy does not support `mode_override` with that mode. Cortex sends no `mode_override`. It collects the body chunks, runs the pipeline once on the whole body, and sends the body back in chunks of 64 KiB or less: the plugin-written body when a plugin changed it, else the original bytes.
- `listener.ext_proc_max_body_bytes`: an int, default 33554432 (32 MiB). Applies only with `full_duplex`; Cortex refuses it with `buffered`, and refuses a negative value. A request over it gets Cortex's own 413 and a session row with `error.kind: "proxy_error"`. A response over it goes to the client unread, and its row has `truncated: true`.
- The body does not wait in Envoy's buffer, so Envoy's buffer limit no longer applies. Cortex's memory per request is bounded by `ext_proc_max_body_bytes`.
- SSE responses are collected whole before the frames are dispatched, as in `buffered` mode. The client gets the response when the stream ends.
- The Envoy filter block (YAML):

```yaml
- name: envoy.filters.http.ext_proc
  typed_config:
    "@type": type.googleapis.com/envoy.extensions.filters.http.ext_proc.v3.ExternalProcessor
    grpc_service:
      envoy_grpc:
        cluster_name: ext_proc_cluster
    processing_mode:
      request_header_mode: SEND
      response_header_mode: SEND
      request_body_mode: FULL_DUPLEX_STREAMED
      response_body_mode: FULL_DUPLEX_STREAMED
      request_trailer_mode: SEND
      response_trailer_mode: SEND
    allow_mode_override: false
    # Without it Envoy removes Content-Length before the body comes back.
    allow_content_length_header: true
```

- [ ] **Step 1: Write the section.** Write it in ASD-STE100 Simplified Technical English, as the neighbouring sections are.
- [ ] **Step 2: Run** `pre-commit run check-doc-links --files docs/framework-architecture.md`. Expected: Passed.
- [ ] **Step 3: Commit** `docs: give the Envoy config for ext_proc full_duplex mode`.

---

## Gate

Run from the worktree root:

```sh
(cd core && GOWORK=off go vet ./... && GOWORK=off go test -race ./config/... ./model/... ./pipeline/... ./sessionapi/... ./reloader/... ./listener/...) && (cd cmd/cortex-envoy && GOWORK=off go vet ./... && GOWORK=off go test ./...) && test -z "$(gofmt -l core cmd/cortex-envoy)" && pre-commit run --from-ref 0e5a726b503b2a966de88c5186f986f2aeb0c4f0 --to-ref HEAD
```

Checked on the base (2026-12-02): `gofmt -l core cmd/cortex-envoy` prints nothing, and `go vet ./...` passes in `core` and in `cmd/cortex-envoy`. No step was changed.

## For a human after review

Needs T1-T4 merged or checked out.

1. Build `cortex-envoy` from the branch: `cd cmd/cortex-envoy && GOWORK=off go build -tags "$(scripts/profile-tags/<profile>)" -o /tmp/cortex-envoy .` (pick the profile the sidecar image uses).
2. Run it on the host with a config that has `mode: envoy-sidecar`, `listener.ext_proc_body_mode: full_duplex` and an `inference-parser` outbound plugin.
3. Start an Envoy 1.37 container with the filter block from `docs/framework-architecture.md` in front of `cortex-envoy` on the host (`ext_proc_cluster` points at `host.containers.internal:9090`), and an upstream that echoes.
4. Send a 5 MiB model request through Envoy, and have the upstream return a 5 MiB response. Check: both pass, the session API (`:9094`) shows a request row and a response row, and neither has `truncated`.
5. Set `ext_proc_max_body_bytes: 1048576`, restart, and repeat. Check: the request gets 413 with a `proxy_error` row; a 2 MiB response with a small request passes with `truncated: true`.
6. Post the result on #2216.
