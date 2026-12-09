# Timeline Reveal Pages Back Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Enter on an older point of the agentop Timeline lands the events cursor on that event. When the event is older than the held events, the events pane loads older pages, one at a time, until it finds the event or reaches the oldest event the proxy holds.

**Architecture:** One new helper, `revealOrPageBack`, in `cmd/agentop/tui/paging.go`. The `snapshotLoadedMsg` and `olderPageLoadedMsg` arms in `app.go` call it. It reuses `loadOlderPage` and `applyOlderPage` (the `▲` row code) and its cap of 3 held pages. No new API.

**Tech Stack:** Go, bubbletea. No new dependencies.

**Spec:** issue #2451 (`gh issue view 2451`). The issue is the spec. Base: `main` at `df15b4595b35eee66df9415328d7445fbdd83712`.

## Global Constraints

- Tests wait on messages, not on the clock. Drive the model with `m.Update(...)` and the message values. No `time.Sleep` (the `check-test-timing` pre-commit hook rejects it).
- Mutation-check each fix: put the bug back and see its test fail.
- Commit with `git commit -s`. End each commit message with `Assisted-By: Claude (Anthropic AI) <noreply@anthropic.com>`.
- `cmd/agentop` is linked into `cortex`. Vet and build `cmd/cortex` too.
- Do not change how linked events are found (`linked.go`, `eventSession`, `ownOldest`).
- Do not change `blockOpen` or `events_blocks.go` (#2450 changes them).

## Decisions made for this plan

1. **One task, one PR.** About 45 lines of code and 250 lines of tests. The code and its tests share every function, so a split gives no parallel work.
2. **Messages.** Three cases, one message each:
   - Target older than the session's own oldest held event, and the proxy has nothing older (`m.olderNotFetched[id] == 0`, or `m.paging[id] != nil && m.paging[id].serverOldest > m.revealSeq`): `refuse("that event is no longer held by the proxy")`.
   - `loadOlderPage` returns nil (it refused, for example "this proxy is too old to page back"): clear the reveal and show nothing more. Its own message stays.
   - Target not older than the own oldest held event, but not on screen (for example, a filter hides it): `refuse("that event is not shown in this view")`. Reason: the prototype said "no longer held by the proxy" here, which is false when the event is held.
3. **Snapshot `serverOldest` is not stored.** After the snapshot, the walk uses only `olderNotFetched`. The first older page sets `st.serverOldest`, and the next check uses it. Cost: at most one extra page in the rare case that the proxy dropped the target after the snapshot count. Reason: no new state.
4. **Clear the reveal in `returnToTail`**, at the start, before its early returns. `G` on a paged-back timeline calls it (`keys.go`), and so do tests. One place covers every caller.
5. **Clear the reveal in the `olderPageFailedMsg` arm** of `app.go`, only when `m.revealSess == msg.id`, before `failOlderPage`. `failOlderPage` already shows the failure.
6. **Leaving the events pane (esc) during a walk** is not a cursor move and is out of scope. The page in flight lands, and the arm does not continue the walk because `m.pane != paneEvents`.

## File map

- Modify `cmd/agentop/tui/paging.go`: add `revealOrPageBack`; clear the reveal in `returnToTail`.
- Modify `cmd/agentop/tui/app.go`: `snapshotLoadedMsg`, `olderPageLoadedMsg` and `olderPageFailedMsg` arms.
- Create `cmd/agentop/tui/reveal_pageback_test.go`: the new tests.
- No existing test expects the old message "that event is older than the loaded tail" (checked on the base: the only hit is `app.go:1953`). `TestTimelineEnter_RevealIsTiedToItsSession` (`timeline_pane_test.go:594`) tests a failed snapshot and a session mismatch only, and does not change. Do not modify `timeline_pane_test.go`.

## Task T1: Page back to the reveal target

Depends on: none

**Files:** `cmd/agentop/tui/paging.go`, `cmd/agentop/tui/app.go`, `cmd/agentop/tui/reveal_pageback_test.go`.

Estimated counted lines: 300.

- [ ] **Step 1: Pin the linked-event behaviour on the base code.** On the base, `revealPendingSeq` (`timeline_pane.go:582`) matches only an event with `e.Seq == m.revealSeq && eventSession(id, e) == id`, so a linked event never takes the cursor. Write `TestRevealPageBack_LinkedEventSameSeq` in `reveal_pageback_test.go`. Build the events as `pagedEvents(501, 10)` plus, in front of them, a copy of one event with `SessionID = "pending:claude-code@1.1"` and `Seq = 505` (the linked-event form that `TestApplyOlderPage_CountsOnlyTheSessionsOwnEvents` in `linked_test.go` uses). Start from `olderRowModel(t)`, set `m.revealSeq, m.revealSess = 505, "sess-1"`, and deliver `snapshotLoadedMsg{id: "sess-1", events: <those 11 events>, olderNotFetched: 500, serverOldest: 1}`. Assert: `m.selectedEvent().Seq == 505`, `m.selectedEvent().SessionID` is not the linked id, the reveal is cleared, and the returned cmd is nil (no page load). Run it on the base code: it must pass there, and it must pass after the change.

- [ ] **Step 2: Write the failing tests** in `reveal_pageback_test.go`. Use `olderRowModel(t)` (`older_notice_test.go`: seqs 501..510, `olderNotFetched["sess-1"] = 500`, a client at `http://127.0.0.1:1`) and `pagedEvents(start, n)` (`paging_test.go`). Set the reveal with `m.revealSeq, m.revealSess = 100, "sess-1"`, then deliver `snapshotLoadedMsg{id: "sess-1", events: pagedEvents(501, 10), olderNotFetched: 500, serverOldest: 1}`. Read the generation of the in-flight page from `m.paging["sess-1"].wantGen`. Tests:
  1. A reveal older than the tail: the `Update` returns a non-nil cmd, `m.paging["sess-1"].loading` is true, `m.flash` is `loadingOlder` (no refusal), and `m.revealSeq == 100`.
  2. Then `olderPageLoadedMsg{id, gen, events: pagedEvents(301, 200), serverOldest: 1}`: a new page load starts (new `wantGen`, `loading` true), reveal still 100.
  3. Then `olderPageLoadedMsg{..., events: pagedEvents(1, 300), serverOldest: 1}`: `m.selectedEvent().Seq == 100`, `m.revealSeq == 0 && m.revealSess == ""`, `loading` false, returned cmd is nil.
  4. `olderNotFetched` = 0 in the snapshot: `m.flash` is "that event is no longer held by the proxy", reveal cleared, no page load (`m.paging["sess-1"] == nil`).
  5. A page fails during the walk: `m.Update(olderPageFailedMsg{id, gen, err})` clears the reveal. A later `snapshotLoadedMsg` does not move the cursor from where the table put it, and starts no page load.
  6. `m.returnToTail()` during the walk (after the first page landed, so `m.paging` is not tentative) clears the reveal. The tail `snapshotLoadedMsg` starts no page load.
  7. A cursor move during the walk (`m.handleKey(tea.KeyMsg{Type: tea.KeyDown})` on the events pane) clears the reveal. The in-flight page lands, and its `Update` returns nil with `loading` false.
  8. Target in a closed subagent block on an older page: the older page carries the target event with `Subagent: "agent-x"`. After it lands, the block is open and the cursor is on the target.
  9. `loadOlderPage` refuses: the snapshot carries `pagedEvents(501, 10)` with every `Seq` set to 0, and `olderNotFetched: 500`. The flash is exactly "this proxy is too old to page back", the reveal is cleared, and `m.paging["sess-1"] == nil`.

  For test 7, `KeyDown` reaches the events-pane fallthrough in `handleKey` (`keys.go:1005`), which clears the reveal. For test 6, call `m.returnToTail()` directly; it needs `m.paging["sess-1"] != nil`, so call it after the first page lands.

  Run: `cd cmd/agentop && GOWORK=off go test ./tui/ -run 'TestRevealPageBack' -count=1`. Expected: tests 1-3 and 5-9 fail.

- [ ] **Step 3: Add `revealOrPageBack`** to `paging.go`:

```go
// revealOrPageBack lands a pending Timeline reveal on its event. An event older than the held
// events loads the page before them, and that page lands here again, so the reveal walks back
// until it finds the event or reaches the oldest event the proxy holds.
func (m *model) revealOrPageBack(id string) tea.Cmd {
	if m.revealSess != id || m.revealPendingSeq() {
		return nil
	}
	target := m.revealSeq
	m.revealSeq, m.revealSess = 0, ""
	own := ownOldest(m.events[id], id)
	// Seq 0 is a proxy that predates Seq: loadOlderPage refuses it with its own message.
	if own == nil || (own.Seq != 0 && target >= own.Seq) {
		m.refuse("that event is not shown in this view")
		return nil
	}
	if st := m.paging[id]; m.olderNotFetched[id] == 0 || (st != nil && st.serverOldest > target) {
		m.refuse("that event is no longer held by the proxy")
		return nil
	}
	cmd := m.loadOlderPage() // nil when it refused; its own message stays
	if cmd != nil {
		m.revealSeq, m.revealSess = target, id
	}
	return cmd
}
```

  Test 9 uses held events with `Seq` 0 and `olderNotFetched > 0`. `loadOlderPage` refuses with "this proxy is too old to page back", and no second message shows.

- [ ] **Step 4: Wire the arms in `app.go`.**
  - `snapshotLoadedMsg`: replace the `if m.revealSess == msg.id && !m.revealPendingSeq() { ... refuse(...older than the loaded tail...) }` block with `cmd = m.revealOrPageBack(msg.id)` (declare `var cmd tea.Cmd` before the `if m.pane == paneEvents ...`), and `return m, cmd` at the end of the arm.
  - `olderPageLoadedMsg`: after `m.rebuildEventsTable()` inside the pane check, `cmd = m.revealOrPageBack(msg.id)`; `return m, cmd`.
  - `olderPageFailedMsg`: before `m.failOlderPage(msg)`, `if m.revealSess == msg.id { m.revealSeq, m.revealSess = 0, "" }`.

- [ ] **Step 5: Clear the reveal in `returnToTail`** (`paging.go`): first line of the function, `m.revealSeq, m.revealSess = 0, ""`.

- [ ] **Step 6: Check old tests.** No test expects the old message (see the file map). Run `GOWORK=off go test ./tui/ -run 'TestTimelineEnter|TestOlderRow|TestApplyOlderPage' -count=1` from `cmd/agentop` and see them pass.

- [ ] **Step 7: Run and mutation-check.** Run `cd cmd/agentop && GOWORK=off go test ./tui/ -count=1`. All pass. Then, one at a time, remove each of: the `olderPageFailedMsg` clear, the `returnToTail` clear, the `cmd = m.revealOrPageBack` call in the `olderPageLoadedMsg` arm, and the `serverOldest`/`olderNotFetched` check. Each time, see at least one new test fail, then restore.

- [ ] **Step 8: Commit.** `git commit -s` with subject `Fix: Page back to the Timeline reveal target` and the `Assisted-By` line.

## PRs

| PR | Title | Parent | Tasks | estLines |
|---|---|---|---|---|
| P1 | `Fix: Page back to the Timeline reveal target` | none | T1 | 300 |

## Gate

From the worktree root:

```sh
(cd cmd/agentop && GOWORK=off go vet ./... && test -z "$(gofmt -l .)") && scripts/dev/go-test-shards.sh -race cmd/agentop/tui && (cd cmd/cortex && GOWORK=off go vet ./... && GOWORK=off go build ./...) && pre-commit run --from-ref df15b4595b35eee66df9415328d7445fbdd83712 --to-ref HEAD
```

## For a human after review

- Manual check on a real long session (needs a running proxy, so not a task): open agentop, go to the Timeline of a session with more than 2,000 events, move to an early point and press Enter. Expect "loading older…" and then the cursor on that event. Needs T1.
- If #2450 merges first, rebase this branch onto it and run the gate again.
