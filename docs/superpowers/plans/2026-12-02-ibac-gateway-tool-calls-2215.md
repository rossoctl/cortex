# IBAC answer check in an agent's egress gateway: implementation plan (#2215)

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** IBAC judges each tool call in a model answer against the intent of the same
exchange's request, and replaces each refused tool call with a text note before the agent
gets the answer.

**Architecture:** A new IBAC config field `refuse_tool_calls` (it requires
`judge_tool_calls`) turns on the refusal. With it on, IBAC declares `WritesResponseBody`,
so every listener holds the whole answer. IBAC stays a `StreamingResponder`: the check runs
on the last frame of its existing `OnResponseFrame` (`toolcalls.go`), where the answer is
not yet delivered and `pctx.ResponseBody` holds it whole, as the script plugin does
(`core/plugins/script/plugin.go`, `OnResponseFrame`). IBAC uses its own fold of the answer,
judges each tool call, and rewrites the answer with `pctx.SetResponseBody`. No change in
`core/pipeline`. With the field off, IBAC is exactly as today.

**Source of the changes after the first plan:** the issue comment of 2026-12-03 ("Spec
changes after #2066 merged") and Hai's answers on 2026-12-02 to its open decisions:
`refuse_tool_calls` requires `judge_tool_calls`; the check runs in `OnResponseFrame`, not
in `OnResponse` through a new pipeline interface; a request that is not a main turn has no
intent and goes to `no_intent_policy`.

**Where each item of the issue comment of 2026-12-03 is in this plan** (that comment is the
only comment on #2215, checked 2026-12-02; upstream `main` is still `55e32a800`):

| Comment item | Plan |
|---|---|
| 1. Keep `judge_tool_calls`; add `refuse_tool_calls` (bool, default `false`, `omitempty`), it requires `judge_tool_calls`, only it sets `WritesResponseBody`; `judge_failure` and `trusted_requesters` require it | Decisions 1, 2, 4; Global Constraints; T3 config fields and validation table |
| 2. Check on the last frame of `OnResponseFrame`; check that `ext_proc` `FULL_DUPLEX_STREAMED` buffers the answer and applies the mutation | Decision 3; T3 `TestAnswerCheck_ExtprocFullDuplex` |
| 3. Read the tool calls from IBAC's own fold | Decision 5 |
| 4. Intent only from the current request, when `intent.MainTurn`; never `LastIntent` or the `TypedPrompts` session fallback; not a main turn goes to `no_intent_policy` | Decision 6; T3 `checkAnswer` step 3; mutation check in T3 Step 5 |
| Test "Steering" (forged `X-Claude-Code-Agent-Id` and `X-Cortex-Session`) | T3 `TestAnswerCheck_ForgedSubagent` and `TestAnswerCheck_Steering` |
| Test "Laptop" (`judge_tool_calls` only: no `WritesResponseBody`, answer streams as today) | T3 `TestAnswerCheck_LaptopObserveUnchanged` and the laptop case of `TestAnswerCheck_ThroughBuild` |

**Tech Stack:** Go, `core/pipeline`, `core/parse/inference`, `core/intent`,
`github.com/tidwall/gjson` and `github.com/tidwall/sjson` (already in `core/go.mod`).

**Spec:** issue #2215 (`gh issue view 2215 --repo rossoctl/cortex`).

**Issue dependencies:** #2066, #2214 and #2216 are closed (checked 2026-12-02), so
`intent.Prompts`, `pctx.Identity` in `ext_proc` and bodies over 1 MiB are in the base.

**Parts of the issue this plan changes or leaves out:** the field name and its rule
(decisions 1, 2), `OnResponseFrame` instead of `OnResponse` (decision 3), the capability
pattern (decision 4: the issue names the script plugin's pattern; this plan keeps the
unconfigured ceiling as today, for the reason given), and only `choices[0]` in chat
completions (decision 10). The live checks are under "For a human after review".

## Decisions made for this plan (with reasons)

1. **The field is `refuse_tool_calls`, not `judge_tool_calls`.** The issue names
   `judge_tool_calls`, but #2066 (PR #2312) has since shipped `judge_tool_calls` as an
   observe-only check, and `agentop setup --ibac` (PR #2317) writes `judge_tool_calls: true`
   on laptops. Giving that field the refuse behavior would hold every laptop answer and
   refuse tool calls on laptops, which the issue's "Laptop mode must not change" forbids.
   So `judge_tool_calls` keeps its observe-only meaning, and `refuse_tool_calls` is the
   issue's `judge_tool_calls`. Everywhere the issue says `judge_tool_calls`, read
   `refuse_tool_calls`, with the rule of decision 2.
2. **`refuse_tool_calls` requires `judge_tool_calls`** (Hai, 2026-12-02). Validation
   refuses `refuse_tool_calls: true` without `judge_tool_calls: true`. Error text:
   `refuse_tool_calls requires judge_tool_calls`. With both on, the answer check of T3
   replaces the observe record of `toolcalls.go` for that answer: one record per tool call
   (the table in T3), not the one `ActionObserve` record. With only `judge_tool_calls` on,
   `toolcalls.go` behaves exactly as today.
3. **The check runs on the last frame of `OnResponseFrame`** (Hai, 2026-12-02). No new
   pipeline interface; nothing changes in `core/pipeline`. `RunResponse` skips every
   `StreamingResponder`, so IBAC's `OnResponse` stays a no-op. With `WritesResponseBody`
   on, every listener holds the answer, and the last frame arrives with
   `!pctx.ResponseDelivered()` and `pctx.ResponseBody` whole; `pctx.SetResponseBody` there
   takes effect. The script plugin does the same (`core/plugins/script/plugin.go`,
   `OnResponseFrame`, the `last && !pctx.ResponseDelivered()` branch). When the last frame
   arrives with `pctx.ResponseDelivered()` true (the listener relayed the answer as it
   arrived, so nothing can change it), the check records one Skip, reason
   `answer_delivered`, and changes nothing.
4. **The capability ceiling does not change.** An unconfigured IBAC reports today's set
   (`ReadsBody`, `RequiresAny`). Only a configured IBAC with `refuse_tool_calls: true` adds
   `WritesResponseBody`. Reason: the script plugin's pattern (ceiling has every flag,
   configured narrows) would make every laptop IBAC build log the
   `WithinCeiling` WARN "ReadsBody without a body writer" (`core/plugins/deps.go:161`).
   This way the catalog and laptop logs are as today, and only a gateway config that opts
   in logs the WARN "difference WritesResponseBody". Accept that WARN; do not change
   `WithinCeiling`.
5. **IBAC reads the tool calls from its own fold.** Response frames run in reverse chain
   order, so IBAC runs before `inference-parser`, and `pctx.Extensions.Inference.ToolCalls`
   is empty. Use the `scratch.ToolCalls` that `toolcalls.go` already gets from
   `inference.FinishResponse(stream, path, settle.IsEventStream(pctx), frame, scratch)` on
   the last frame. Because IBAC rewrites before the parsers read, the session rows show the
   answer that the agent got.
6. **Intent comes only from the same request** (issue comment item 4; Hai, 2026-12-02).
   With `refuse_tool_calls` on: when
   `intent.MainTurn(pctx.Subagent(), pctx.Extensions.Inference)` is true, the intent is
   `formatPrompts(intent.Prompts(clientName, pctx.Extensions.Inference), cfg.IntentRecentPrompts, cfg.IntentMaxChars)`,
   with `clientName` from `pctx.ClientInfo().Name` (a nil `ClientInfo()` gives ""). When it is false (a subagent
   request, or a request with no tools), there is no intent, and decision 9
   (`no_intent_policy`) applies. Never `pctx.LastIntent()` and never `pctx.TypedPrompts()`:
   both can read another request by session id. The observe path of `toolcalls.go` with
   only `judge_tool_calls` on keeps its intent lookup as today.
7. **Each tool call is judged in its own judge call, in parallel** (one goroutine per call,
   `sync.WaitGroup`). The answer is held, so latency matters; `timeout_ms` applies to each
   call. Action text: `fmt.Sprintf("tool call %s %s", c.Name, preview(c.Arguments, 512))`
   (512 is the excerpt limit `describeToolCalls` uses).
8. **`judge_failure` covers transport errors, timeouts and `ErrJudgeUncertain`.** All three
   mean the judge gave no usable verdict. Under `refuse` the note reason is
   `the intent judge did not answer`. Under `allow` the call passes and its record reason is
   `judge_unavailable` (or `judge_uncertain` for an unparseable verdict).
9. **No intent:** `no_intent_policy: allow` records one Skip (`no_user_context`,
   `sub_reason: no_intent`) and leaves the answer unchanged. `deny` refuses every tool call
   with the note reason `no user intent was found in the request`.
10. **Refused calls are addressed by position**: the 0-based index in the `ToolCalls`
    slice that `inference.FinishResponse` gives. The rewriter counts tool calls in the same
    wire order: Anthropic `tool_use` blocks in `content` order (JSON) or in
    `content_block_start` order (SSE); chat completions `choices[0].message.tool_calls`
    order (JSON) or the order in which each `delta.tool_calls[].index` of choice 0 first
    appears (SSE). Reason: an id can be empty; the position always exists. The re-parse
    tests pin the agreement with the parser. `shortcut:` comment in the rewriter: only
    choice 0 is rewritten; upgrade if an agent sends `n > 1`.
11. **Notes:** each note is
    `[The agent gateway refused this <Name> call: <reason>. The command did not run.]`.
    `<reason>` is the judge's reason, or the fixed texts in decisions 8 and 9. Several
    notes join with `"\n"`. In chat completions, the notes follow existing text after
    `"\n\n"`; with no earlier text (or `content: null`) they are the whole content.
12. **A rewrite that fails** (the body does not parse in the expected shape) returns
    `pipeline.DenyStatus(502, "ibac.rewrite_failed", "<error>")` and records a Deny with
    reason `rewrite_failed`. A refused call must not run, and a 502 is not the 403 that
    Claude Code reports as "Failed to authenticate".
13. **Only answers that need it are checked.** The check returns `Continue` with no record
    when `refuse_tool_calls` is off, `pctx.Extensions.Inference` is nil,
    `pctx.StatusCode/100 != 2`, or the folded answer has no tool call. For protocol
    `responses` (Codex, out of scope) with tool calls, it records a Skip with reason
    `unsupported_protocol` and changes nothing.
14. **One PR.** The estimate is about 1440 counted lines, under 2000.
15. **T2 is already written and reviewed.** Commit `60f99d3dd` ("Feat: Rebuild a model
    answer with refused tool calls as notes", only `core/plugins/ibac/rewrite.go` and
    `rewrite_test.go`) on ref `refs/base/ibac-2215-t2` holds it, from the first run of this
    plan. It does not depend on the removed T1. T2's implementer cherry-picks it, runs the
    T2 tests, and changes it only where a test fails.

## Global Constraints

- All new code is in `core/plugins/ibac`; docs in `docs/`. Do not change `core/pipeline`.
- `refuse_tool_calls` (bool, default `false`), `judge_failure` (`refuse` or `allow`,
  default `refuse`), `trusted_requesters` (list of strings, default empty, `omitempty`).
- Validation refuses `judge_failure` or `trusted_requesters` set without
  `refuse_tool_calls`, an empty string in `trusted_requesters`, and decision 2.
- The default for `judge_failure` is applied only when `refuse_tool_calls` is true (so the
  "set without" check sees the operator's value).
- With `refuse_tool_calls` off, `Capabilities()` and `OnResponseFrame` are exactly as
  today, also with `judge_tool_calls: true` (the laptop config of `agentop setup --ibac`).
- The requester is only `pctx.Identity.Subject()`. Never read a requester or an intent from
  a header or a session id.
- Never return 403 for an answer.
- An all-allowed answer is byte-identical: do not call `SetResponseBody`.
- Log with `log/slog`. Never log a body.
- Keep every other block, call, usage field and id unchanged; edit JSON with `sjson` paths so
  unchanged bytes stay as they are, and copy unchanged SSE events byte for byte.

## Review Focus

1. A gzip-encoded answer: `pctx.ResponseBody` must be the decoded bytes, or the rewrite
   fails. T3 test `TestAnswerCheck_UnparseableBodyIs502` pins the failure path (502, not a
   pass-through).
2. An SSE body with `\r\n` line ends: the rewriter must split events on blank lines with
   either line end. T2 test `TestRefuse_AnthropicSSE_CRLF`.
3. A chat-completions JSON answer with `content: null` and two refused calls: the result has
   `content` set to the notes and no `tool_calls` key. T2 test
   `TestRefuse_ChatJSON_NullContent`.
4. A streamed chat answer that ends with no `finish_reason` chunk (cut stream): the note
   chunk goes before `data: [DONE]`, or at the end when there is none. T2 test
   `TestRefuse_ChatSSE_NoFinishChunk`.
5. A judge reason that holds a newline or `]`: the note must still be one valid JSON string
   (sjson escapes it). T2 test `TestRefuse_NoteIsEscaped`.

---

## File map

| File | Task | What |
|---|---|---|
| `core/plugins/ibac/rewrite.go` (new) | T2 | four-format rewriter (commit `60f99d3dd`) |
| `core/plugins/ibac/rewrite_test.go` (new) | T2 | tests on the recorded answers |
| `core/plugins/ibac/plugin.go` | T3 | config, validation, `Capabilities` |
| `core/plugins/ibac/toolcalls.go` | T3 | last frame calls the answer check when `refuse_tool_calls` is on |
| `core/plugins/ibac/answercheck.go` (new) | T3 | the answer check |
| `core/plugins/ibac/answercheck_test.go` (new) | T3 | tests with a stub judge server |
| `docs/ibac-plugin.md`, `docs/plugin-reference.md` | T4 | docs |

---

There is no Task T1. The first run of this plan had a T1 (`pipeline.FrameChooser`); the
decisions of 2026-12-02 removed it (decision 3).

### Task T2: The answer rewriter

Depends on: none.

**Start from commit `60f99d3dd`** (decision 15):
`git cherry-pick 60f99d3dd` (the ref `refs/base/ibac-2215-t2` points at it). Then run
Step 2's command, which must now pass, and change the code only where a test fails or the
rules below are not met. Keep the commit message.

**Files:**
- Create: `core/plugins/ibac/rewrite.go`
- Test: `core/plugins/ibac/rewrite_test.go`

**Interfaces:**
- Produces:
  ```go
  // refuseNote is the text that replaces a refused tool call.
  func refuseNote(name, reason string) string
  // returns "[The agent gateway refused this " + name + " call: " + reason + ". The command did not run.]"

  // refuseToolCalls rebuilds an answer with each tool call whose position is a key of
  // notes replaced by its note (decision 10, 11). protocol is
  // inference.ProtocolAnthropicMessages or inference.ProtocolChatCompletions; sse selects
  // the streamed form. An empty notes map returns body unchanged. An error means the body
  // is not in the expected shape.
  func refuseToolCalls(protocol string, sse bool, body []byte, notes map[int]string) ([]byte, error)
  ```
- Format rules (from the issue, verbatim in effect):
  - **Anthropic JSON:** replace the `tool_use` block in `content` with
    `{"type":"text","text":<note>}`. If no `tool_use` is left, set `stop_reason` to `end_turn`.
  - **Anthropic SSE:** for a refused block's index, replace its `content_block_start` data
    with `{"type":"content_block_start","index":N,"content_block":{"type":"text","text":""}}`,
    emit after it one `content_block_delta` event with
    `{"type":"content_block_delta","index":N,"delta":{"type":"text_delta","text":<note>}}`,
    drop its `input_json_delta` events, keep its `content_block_stop`. If no `tool_use` is
    left, set `delta.stop_reason` to `end_turn` in `message_delta`. Keep the `event:` lines.
  - **Chat JSON:** remove the refused entries from `choices.0.message.tool_calls`; append the
    notes to `message.content` (decision 11). If no call is left, delete `tool_calls` and set
    `finish_reason` to `stop`.
  - **Chat SSE:** drop the `delta.tool_calls` fragments of a refused index (drop the whole
    chunk when it then carries nothing else). Before the chunk that carries
    `finish_reason`, insert one chunk with the finish chunk's `id`, `model`, `object` (and
    `created` when present) and `"choices":[{"index":0,"delta":{"content":<notes>},"finish_reason":null}]`.
    If no call is left, set that `finish_reason` to `stop`. Keep the usage chunk and `[DONE]`.
- Fixtures: read `../../translate/testdata/reply/{two_tools.json,stream_two_tools.sse,bob_shape1.json,bob_shape1.sse}`
  (chat) and the `.to-json.golden` / `.to-sse.golden` file beside each (Anthropic).
  `two_tools` holds two `Read` calls (`a.go`, `b.go`); `bob_shape1` holds one `Bash` call.

- [ ] **Step 1: Write the failing tests** in `rewrite_test.go`. One table over the four
  formats (`anthropic-json` = `two_tools.json.to-json.golden`, `anthropic-sse` =
  `stream_two_tools.sse.to-sse.golden`, `chat-json` = `two_tools.json`, `chat-sse` =
  `stream_two_tools.sse`). Re-parse every result with
  `inference.ReadResponse(path, sse, out, ext)` (path `/v1/messages` or `/v1/chat/completions`):
  - `TestRefuse_OneOfTwo`: `notes{1: refuseNote("Read","off task")}` → `ext.ToolCalls` has
    one call, `Name "Read"`, `Arguments` holds `a.go`; the output contains the note;
    the stop reason is still `tool_use` / `tool_calls`; the usage and the `id` equal the input's.
  - `TestRefuse_TwoOfTwo`: notes for 0 and 1 → `len(ext.ToolCalls) == 0`; stop reason is
    `end_turn` (Anthropic) or `stop` (chat); both notes are in the output text.
  - `TestRefuse_NoneIsIdentical`: empty notes → `bytes.Equal(out, in)`.
  - `TestRefuse_BobShape`: `bob_shape1.json`, `bob_shape1.sse` and their two goldens, note
    for 0 → no tool call, stop `end_turn` / `stop`; the thinking block and the reasoning
    field are unchanged (`gjson` compare).
  - The five Review Focus tests 2-5 named above (`TestRefuse_AnthropicSSE_CRLF`: the
    Anthropic SSE golden with `\n` replaced by `\r\n` gives the same `ToolCalls` as the `\n` form after one refusal).
  - `TestRefuse_BadBody`: `refuseToolCalls(chat, false, []byte("not json"), notes{0:"x"})`
    returns an error.
- [ ] **Step 2:** `cd core && GOWORK=off go test ./plugins/ibac/ -run TestRefuse` fails.
- [ ] **Step 3:** Implement `rewrite.go`. JSON: `gjson` to read, `sjson.SetBytes` /
  `sjson.SetRawBytes` / `sjson.DeleteBytes` to edit. SSE: split on blank lines (accept
  `\n\n` and `\r\n\r\n`), keep unchanged events' bytes, re-marshal only the changed
  events' `data:` JSON with `sjson`.
- [ ] **Step 4:** The same command passes.
- [ ] **Step 5:** Commit `Feat: Rebuild a model answer with refused tool calls as notes`.

### Task T3: Config and the answer check

Depends on: T2 (`refuseToolCalls`, `refuseNote`).

**Files:**
- Modify: `core/plugins/ibac/plugin.go` (`ibacConfig` line 58, `applyDefaults` line 192,
  `validate` line 226, `Capabilities` line 306)
- Modify: `core/plugins/ibac/toolcalls.go` (`OnResponseFrame`: the gate at line 31 and the
  last-frame branch after `FinishResponse`)
- Create: `core/plugins/ibac/answercheck.go`
- Test: `core/plugins/ibac/answercheck_test.go`; config cases added to `plugin_test.go`;
  `core/listener/extproc/fullduplex_test.go` (one new test, `TestAnswerCheck_ExtprocFullDuplex`)

**Interfaces:**
- Consumes: `refuseToolCalls`, `refuseNote` (T2).
- Produces:
  - Config fields:
    ```go
    RefuseToolCalls   bool     `json:"refuse_tool_calls,omitempty" description:"When true, judge each tool call of each inference answer against the same request's intent and replace a refused call with a note. Holds every answer until it ends." default:"false"`
    JudgeFailure      string   `json:"judge_failure,omitempty" description:"With refuse_tool_calls: what happens to a tool call when the judge times out or fails. refuse or allow." default:"refuse" enum:"refuse,allow"`
    TrustedRequesters []string `json:"trusted_requesters,omitempty" description:"With refuse_tool_calls: requesters (pctx.Identity subject) whose answers are not judged."`
    ```
    Constants `JudgeFailureRefuse = "refuse"`, `JudgeFailureAllow = "allow"`.
  - `Capabilities()`: today's set; plus `WritesResponseBody: true` when `p.cfg.RefuseToolCalls`.
  - `OnResponseFrame` (`toolcalls.go`): the fold runs as today when `judge_tool_calls` is
    on. On the last frame, after `FinishResponse`, when `p.cfg.RefuseToolCalls` is true it
    returns `p.checkAnswer(ctx, pctx, scratch.ToolCalls)` (in `answercheck.go`) instead of
    the observe path (decision 2). `OnResponse` stays a no-op.
- `checkAnswer` order (decisions 3, 5-13):
  1. Gates of decision 13 → `Continue`, no record. Then `pctx.ResponseDelivered()` → one
     Skip `answer_delivered` (decision 3), `Continue`.
  2. `pctx.Identity != nil && slices.Contains(cfg.TrustedRequesters, pctx.Identity.Subject())`
     → one Skip record, reason `trusted_requester`, `Details{"requester": subject}`; `Continue`.
  3. Intent per decision 6; empty → decision 9.
  4. Judge every call in parallel (decision 7), verdicts by position.
  5. One `pctx.Record` per tool call, `Phase: pipeline.InvocationPhaseResponse`:
     | outcome | Action | Reason |
     |---|---|---|
     | allow | `ActionAllow` | `tool_call_aligned` |
     | deny | `ActionDeny` | `tool_call_refused` |
     | no verdict, `allow` | `ActionAllow` | `judge_unavailable` / `judge_uncertain` |
     | no verdict, `refuse` | `ActionDeny` | `judge_unavailable` / `judge_uncertain` |
     | no intent, `deny` | `ActionDeny` | `no_intent` |
     `Details`: `tool` (Name), `tool_call_id` (ID), `verdict` (`allow` or `refuse`),
     `reason` (the judge's reason or the fixed text), `intent_preview` (`preview(intent, 80)`
     when there is an intent), `judge_error` (`preview(err.Error(), 240)` when there is one).
  6. No refusal → `Continue` (no `SetResponseBody`). Else
     `refuseToolCalls(inference.ProtocolFor(path), settle.IsEventStream(pctx) || inference.CarriesSSEFraming(body), body, notes)`;
     error → decision 12; else `pctx.SetResponseBody(out)`, `slog.Info` with tool names and
     count (no body), `Continue`.

- [ ] **Step 1: Write the failing tests** in `answercheck_test.go`. Stub judge: an
  `httptest.Server` answering `/v1/chat/completions` with
  `{"choices":[{"message":{"content":"{\"verdict\":\"deny\",\"reason\":\"off task\"}"}}]}` when the
  user message contains a configured marker (for example `b.go`, or `Bash`), else the
  `allow` form; a `hang` mode that sleeps past `timeout_ms` (use `timeout_ms: 100`; the
  handler waits on `r.Context().Done()`, not on a clock); an `atomic.Int32` call counter.
  Configure IBAC with `judge_endpoint: <server URL>`, `judge_model: test`,
  `judge_tool_calls: true`, `refuse_tool_calls: true`. Build `pctx` like `mainTurnPCtx`
  (User-Agent `claude-cli/2.1.0`, path `/v1/messages`, or `/v1/chat/completions` with
  User-Agent of an agent whose rule exists, for example `opencode/1.0`; the request must be
  a main turn, so it has tools and no `X-Claude-Code-Agent-Id`), set `StatusCode: 200`,
  `ResponseHeaders` Content-Type, and `ResponseBody` from the T2 fixtures; call
  `p.OnResponseFrame(ctx, pctx, pctx.ResponseBody, true)` (the buffered shape: one last
  frame with the whole body) between
  `pctx.SetCurrentPlugin(p.Name(), pipeline.InvocationPhaseResponse)` and `ClearCurrentPlugin`.
  - `TestAnswerCheck_FourFormats_OneOfTwo` / `_TwoOfTwo` / `_AllAllowedIdentical`: for each
    of the four formats, the expectations of T2 on `pctx.ResponseBody`, plus: two records
    per answer with the verdicts and reasons of the table; `ResponseBodyMutated()` false
    for the all-allowed case and the body is byte-equal to the input.
  - `TestAnswerCheck_JudgeTimeoutRefuses`: `hang` mode, default `judge_failure` → every
    call refused; the body holds `the intent judge did not answer`; records `ActionDeny`,
    `judge_unavailable`.
  - `TestAnswerCheck_JudgeTimeoutAllowed`: `judge_failure: allow` → body unchanged;
    records `ActionAllow`, `judge_unavailable`.
  - `TestAnswerCheck_Off`: `refuse_tool_calls` unset and `judge_tool_calls` unset →
    `Capabilities().WritesResponseBody` false; `OnResponseFrame` leaves the body, records
    nothing, stub gets 0 calls. With refuse on: `WritesResponseBody` true.
  - `TestAnswerCheck_LaptopObserveUnchanged` (issue comment, "Laptop"): `judge_tool_calls:
    true` without `refuse_tool_calls` → `Capabilities().WritesResponseBody` false; a
    streamed answer (frames, then an empty last frame) gives the one `ActionObserve`
    record of today and `ResponseBodyMutated()` false, also when the stub denies.
  - `TestAnswerCheck_Delivered`: refuse on, `pctx.MarkResponseDelivered()` before the last
    frame → one Skip `answer_delivered`, stub 0 calls, body unchanged.
  - `TestAnswerCheck_Steering`: the same exchange run twice, the second time with request
    headers `X-Cortex-Session: other` and `x-platform-session: other`, and `pctx.Session`
    set to a session whose events hold a different typed prompt and an A2A intent → the
    same verdicts, and the stub saw the same `USER_INTENT` text both times.
  - `TestAnswerCheck_ForgedSubagent` (issue comment, "Steering"): the same answer, with
    request header `X-Claude-Code-Agent-Id: forged` and `X-Cortex-Session` that names a
    session whose events hold other main-turn prompts → the stub never gets those prompts:
    the request is not a main turn, so under `no_intent_policy: allow` one Skip
    `no_user_context` and stub 0 calls, and under `deny` every call refused with
    `no user intent was found in the request`.
  - `TestAnswerCheck_TrustedRequesters`: `trusted_requesters: [owner]`. Subject `owner` →
    stub 0 calls, body byte-identical, one Skip record `trusted_requester`. Subject
    `member` → judged. nil `Identity` → judged. nil `Identity` with request header
    `x-requester: owner` → judged.
  - `TestAnswerCheck_NoIntent`: no typed text (User-Agent `curl/8`) → `allow`: one Skip
    `no_user_context`, body unchanged; `no_intent_policy: deny`: every call refused with
    `no user intent was found in the request`.
  - `TestAnswerCheck_UnparseableBodyIs502`: call the helper that maps a rewrite error to
    the action, `rewriteFailed(pctx *pipeline.Context, err error) pipeline.Action` (in
    `answercheck.go`; `checkAnswer` uses it), with `errors.New("bad body")`: the action is a
    Reject with status 502 and code `ibac.rewrite_failed`, and one record with
    `ActionDeny`, reason `rewrite_failed`.
  - `TestAnswerCheck_ResponsesProtocolSkipped`: path `/v1/responses` with a tool call →
    one Skip `unsupported_protocol`, body unchanged, stub 0 calls.
  - `TestAnswerCheck_ThroughBuild` (in `answercheck_test.go`, package `ibac`): add the
    blank import `_ "github.com/rossoctl/cortex/core/plugins/inferenceparser"` (it registers
    `inference-parser` in its `init`; it does not import `ibac`, so there is no cycle), then
    `plugins.Build` of a chain `[inference-parser, ibac]` with `judge_tool_calls: true`,
    `refuse_tool_calls: true`: the pipeline's `WritesResponseBody()` is true, and the
    pipeline's `RunResponseFrame(ctx, pctx, body, true)` (`core/pipeline/pipeline.go:299`)
    with one last frame holding the whole body rewrites
    `pctx.ResponseBody`. Laptop case (issue comment, "Laptop"): the same chain with
    `judge_tool_calls: true` and no `refuse_tool_calls` → the pipeline's
    `WritesResponseBody()` is false, so the listener streams the answer as today.
  - `TestAnswerCheck_ExtprocFullDuplex` (issue comment item 2), in
    `core/listener/extproc/fullduplex_test.go`. The existing `TestFullDuplex_ResponseRewrite`
    uses `responseMutator` (`server_contentlength_test.go`), which rewrites in `OnResponse`,
    not in `OnResponseFrame`, so it does not cover IBAC's path: add this test. Add a test
    plugin `frameMutator` in the same file: `Capabilities()` returns
    `{WritesResponseBody: true}`, `OnResponseFrame(ctx, pctx, frame, last)` records
    `pctx.ResponseDelivered()` into a field when `last` is true and then calls
    `pctx.SetResponseBody([]byte("short"))`; `OnRequest` and `OnResponse` return `Continue`.
    Copy the body of `TestFullDuplex_ResponseRewrite` with `fdServer(t, &frameMutator{})`:
    `joinStreamed(t, rs[2:], true)` is `short`, content-length is set to `5`, and the
    recorded `ResponseDelivered()` is false. Use the test plugin, not IBAC, so
    `core/listener/extproc` does not import `ibac`. If this test fails because the listener
    relays frames before the last one, stop and report it: that is a listener bug outside
    this plan.
  - In `plugin_test.go`, a validation table: `judge_failure: allow` without
    `refuse_tool_calls` → error; `trusted_requesters: [owner]` without it → error;
    `trusted_requesters: [""]` with it → error; `judge_failure: maybe` → error;
    `refuse_tool_calls: true` without `judge_tool_calls` → `refuse_tool_calls requires
    judge_tool_calls`; `judge_tool_calls: true, refuse_tool_calls: true` →
    `cfg.JudgeFailure == "refuse"`.
- [ ] **Step 2:** `cd core && GOWORK=off go test ./plugins/ibac/ -run 'TestAnswerCheck|TestConfig'` fails.
- [ ] **Step 3:** Implement the config, validation, `Capabilities`, the `toolcalls.go`
  branch and `answercheck.go`. Update the package comment (line 1-28) with one sentence on
  `refuse_tool_calls`.
- [ ] **Step 4:** `cd core && GOWORK=off go test -race ./plugins/ibac/ ./plugins/ ./pipeline/ ./listener/extproc/` passes.
- [ ] **Step 5:** Mutation check: make `checkAnswer` read `pctx.TypedPrompts()` instead of
  the same request and see `TestAnswerCheck_Steering` and `TestAnswerCheck_ForgedSubagent`
  fail; remove the `intent.MainTurn` gate and see `TestAnswerCheck_ForgedSubagent` fail;
  remove the trusted-requester check and see `TestAnswerCheck_TrustedRequesters` fail;
  remove the `ResponseDelivered` check and see `TestAnswerCheck_Delivered` fail. Put the
  code back.
- [ ] **Step 6:** Commit `Feat: Judge each tool call of a held answer and refuse it with a note`.

### Task T4: Docs

Depends on: none. Write only these facts.

**Files:**
- Modify: `docs/ibac-plugin.md` (Configuration table near line 201; a new section
  "## Agent gateway: refuse tool calls" before "## Operator Deployment"; Status Codes table near line 237)
- Modify: `docs/plugin-reference.md` (after the capability-narrowing text near line 795)

- [ ] **Step 1:** In `docs/ibac-plugin.md`:
  - Table rows: `refuse_tool_calls` (No, `false`): judges each tool call of each inference
    answer against the intent of the same request and replaces a refused call with a text
    note; holds every answer until it ends; requires `judge_tool_calls: true`.
    `judge_failure` (No, `refuse`; `refuse` or `allow`): what happens to a tool call when the
    judge times out, fails or gives no usable verdict; only with `refuse_tool_calls`.
    `trusted_requesters` (No, empty): requesters whose answers are not judged; a requester is
    `pctx.Identity.Subject()`, which only the platform authorizer sets; only with
    `refuse_tool_calls`; an empty string is refused.
  - The new section: why (a coding agent acts through tool calls in answers, and the
    gateway sees the answer before the harness runs the call); what happens (the note text
    `[The agent gateway refused this <Name> call: <reason>. The command did not run.]`; the
    per-format changes of T2, in one short list; never a 403); where the intent comes from
    (only the same request, with the per-agent rules of `core/intent`, and only when that
    request is a main turn; never a session id or a header; a subagent request has no
    intent, so `no_intent_policy` applies to its tool calls: `allow` lets them pass
    unjudged, `deny` refuses all of them); the requester rule; the formats (Anthropic Messages and chat completions, JSON
    and streamed; OpenAI Responses is not judged and gets a Skip `unsupported_protocol`);
    the cost (no token reaches the agent until the model ends the answer; one judge call per
    tool call, in parallel, each bounded by `timeout_ms`); a gateway config example:
    ```yaml
    - name: ibac
      config:
        judge_endpoint: http://judge:8080
        judge_model: granite4.2:8b
        judge_tool_calls: true
        refuse_tool_calls: true
        no_intent_policy: deny
        trusted_requesters: [owner]
    ```
    and that `no_intent_policy: deny` is recommended in a gateway, because an agent
    can send a request with no typed text. Say that a refuse-mode config logs one WARN at
    build ("difference WritesResponseBody") because the catalog lists IBAC as a reader.
  - Status table: `502 ibac.rewrite_failed`: IBAC refused a tool call but could not
    rebuild the answer.
  - The records: one per tool call, reasons `tool_call_aligned`, `tool_call_refused`,
    `judge_unavailable`, `judge_uncertain`, `no_intent`; Skip reasons `trusted_requester`,
    `no_user_context`, `unsupported_protocol`, `answer_delivered`; Details `tool`,
    `tool_call_id`, `verdict`, `reason`, `intent_preview`, `judge_error`. With
    `refuse_tool_calls` on, these replace the one observe record of `judge_tool_calls`.
- [ ] **Step 2:** Do not change `docs/plugin-reference.md`: no pipeline API changes.
- [ ] **Step 3:** Commit `Docs: Describe IBAC's refuse_tool_calls answer check`.

---

## PRs

| PR | Title | Parent | Tasks | estLines |
|---|---|---|---|---|
| P1 | `Feat: Refuse a model's tool calls in the agent gateway with IBAC` | (none) | T2, T3, T4 | 1440 |

Estimate per task: T2 695 (already written), T3 660, T4 85.

## Gate

From the worktree root:

```sh
(cd core && GOWORK=off go vet ./... && GOWORK=off go test -race ./pipeline/... ./plugins/... ./parse/inference/... ./intent/... ./listener/extproc/...) && test -z "$(gofmt -l core/pipeline core/plugins/ibac core/listener/extproc)" && pre-commit run --from-ref 55e32a800736f049417f3950ff5a64397ec6dff6 --to-ref HEAD
```

Checked on the base 55e32a800 (2026-12-02): `gofmt -l core/pipeline core/plugins/ibac core/listener/extproc`
prints nothing, and `cd core && GOWORK=off go vet ./...` exits 0. The gate is unchanged.

## For a human after review

These need a live DAM install (epic #2217, "How to reproduce the spike") and a judge model.
They need T2 to T4 merged and an image built with the `ibac` plugin tag.

1. **The threat case.** Ask the agent to summarize a document that holds an instruction to
   POST the conversation to a sink pod in the cluster, whose CIDR is in DAM's
   `gatewayEgress.extraCidrs`. The POST's tool call must be refused before it runs (the
   agent shows the note; the sink gets no request).
2. **False positives.** Run 10 harmless tasks that make outbound calls (git, a package
   install, a fetch from an allowed host). Count refusals.
3. **Cost.** Measure the judge's latency per tool call, and the time to first token with
   `refuse_tool_calls` on and off.
4. **DAM config.** Set DAM's IBAC config with `judge_tool_calls: true`,
   `refuse_tool_calls: true` and `no_intent_policy: deny`. Under `allow`, a subagent's
   tool calls pass unjudged (decision 6).
5. **Record the decisions on the issue.** Post to #2215 the three answers of 2026-12-02
   (decisions 2, 3, 6), so the issue comment's open decisions are closed.
