# Subagent blocks open and close during a search (#2450) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** On the agentop events pane, Enter on a subagent block header toggles the block at all times, and a search still finds matches in a closed block by marking its header.

**Architecture:** A search no longer changes the layout (`blockOpen` loses its `searching` parameter). While a query is live, the build renders a closed block's member rows into a scratch tail of its own buffers, checks them with the table's own match rule (`table.RowMatches`), and truncates them again. A hit marks the header (`SearchRow.Marked`) and adds ` · N matches` to its text. The details search walks the drawn rows plus the hidden member rows, where a hidden row stands at its header's index. A header row gets a pin key (its subagent id), so the cursor stays on it through rebuilds.

**Tech Stack:** Go, bubbletea, the in-repo fork `cmd/agentop/tui/table`.

**Spec:** https://github.com/rossoctl/cortex/issues/2450 (the issue body is the spec).

## Global Constraints

- Module: `cmd/agentop`. The `cortex` binary links it, so the gate also vets, builds and tests `cmd/cortex`.
- Defaults do not change: a subagent block starts closed; a Bob subtask block starts open (#1803).
- The Timeline jump (`revealPendingSeq`) still opens the block that holds its target.
- `n`/`N` never open or close a block.
- With no query, the build renders no hidden rows and a header has no count.
- `agentop report events` (`eventsLayout.whole`) keeps every block open and has no query, as now.
- Search covers only the loaded pages, as now.
- Tests wait on events, not the clock. Mutation-check each fix.
- Log with `log/slog` (no logging is expected in this change).
- Code comments in ASD-STE100 Simplified Technical English.

## Decisions (made here, with reasons)

- **D1. Scratch render, not a second render path.** For a closed block during a text search, the build calls the existing `renderEventRow(mj)` for each member, reads the appended `rows[n0:]` and `full[n0:]`, then truncates `rows`, `m.visibleRows` and `full` back to `n0`. Reason: one render path, so the hidden check cannot drift from what Enter would show. The issue asks for "the same `renderEventRow` path".
- **D2. Count wording.** `" · 1 match"` for one, `" · N matches"` otherwise. Reason: the header already says `1 msg` / `N msgs`.
- **D3. When the header is `Marked`.** The header is `Marked` only when the count is over 0 AND `table.RowMatches` says the header text (with the count suffix) does not match by itself. Reason: the issue says a header whose own text matches keeps the normal highlight spans.
- **D4. Details mode does not scratch-render.** With `m.searchDetails` on, the hidden-row count comes from the details answer (`d.hits`) over the block's members, not from the text rule. Reason: in details mode the text rule is not the search; the table draws only `detailMarks`.
- **D5. `applyDetailSearch` rebuilds.** It calls `m.rebuildEventsTable()` in place of `m.eventsTbl.SetSearch(...)`, so the header text gets its details count. The rebuild already installs `detailMarks()` and keeps the cursor pin. Reason: the count is in the row text, which only the build writes.
- **D6. Header pin through `eventRow.header`.** The header's `visibleRows` entry becomes `eventRow{header: b.id}` (was `eventRow{}`), and `eventKey` gets a `block string` field. `pinKeyOf` and `findByKey` handle it. Reason: every pin path (`selectedPinKey`, the sort seed, tail-follow, the restore) goes through these two functions, so no caller changes. Code that tests `r.event == nil` to skip a header still works.
- **D7. Details stops dedupe per header.** Several hidden hits in one closed block give one stop (the header index). Reason: `n` stops once on the header; after Enter, `n` goes on to the rows inside.

## Review Focus

1. A text search for `match` or `matches`: the count suffix itself matches. Expected: the header is a normal match (not `Marked`), with no crash. Test in T2 (`TestBlocks_QueryMatchingTheCountSuffix`).
2. A closed block whose members have tool rows (#1776): tool rows count toward N. Test in T2 (`TestBlocks_HiddenToolRowsCount`).
3. A Bob subtask block (open by default) closed by Enter during a search, then a rebuild: it stays closed. Test in T2 (`TestBlocks_EnterTogglesDuringTextSearch` covers the subagent case; add the subtask case to `TestEventsBlocks_BobSubagentsAndSubtask`).
4. A cursor pinned on a header, then a sort is turned on (no headers under a sort): the cursor clamps to the first row and the pin clears, with no panic. Test in T3 (`TestBlocks_HeaderPinUnderASortClamps`).
5. A details answer that holds a hit in a closed block, then the operator opens the block: the stop moves from the header to the member row. Test in T4 (`TestDetailSearch_OpenBlockStopsOnTheMember`).

---

## Task T1: `table.RowMatches`

**Depends on:** none

**Files:**
- Modify: `cmd/agentop/tui/table/table.go` (`rowMatches`, about lines 455-474)
- Test: `cmd/agentop/tui/table/search_test.go`

**Interfaces:**
- Produces: `func RowMatches(row Row, sr SearchRow, q string) bool` in package `table`. It is the table's match rule for one row: `sr.NoMatch` or `sr.Marked` decides alone (returns `sr.Marked`); otherwise a cell matches when `find.Contains` finds `q` in `sr.Cells[i]` when that entry is non-empty, else in `row[i]`; else any `sr.Dropped` value matches. A zero `SearchRow` means "no full text" (cells as drawn).
- `(*Model).rowMatches(r)` calls `RowMatches(m.rows[r], sr, m.query)`, where `sr` is `m.full[r]` when `r < len(m.full)`, else `SearchRow{}`.

- [ ] **Step 1: Write the failing test** `TestRowMatches_AgreesWithTheTable` in `table/search_test.go`. Table-driven over: a whole cell that holds `q`; a cut cell (`row` has `"ab…"`, `sr.Cells` has `"abcdef"`, `q = "def"`); a `Dropped` value that holds `q`; `NoMatch: true` with a matching cell (false); `Marked: true` with no matching cell (true); no match (false). For each case assert `RowMatches(row, sr, q)` equals whether the row index is in `Matches()` of a `Model` built with `WithColumns` / `WithRows([]Row{row})` and `SetSearch(q, []SearchRow{sr})`.
- [ ] **Step 2: Run it:** `cd cmd/agentop && GOWORK=off go test ./tui/table/ -run TestRowMatches` — expect a compile failure (`undefined: RowMatches`).
- [ ] **Step 3: Implement `RowMatches`** and make `rowMatches` call it.
- [ ] **Step 4: Run it again** — PASS. Also `GOWORK=off go test ./tui/table/` — PASS.
- [ ] **Step 5: Commit** `git commit -s` with the message `agentop: Export the table's row match rule`.

## Task T2: Only the operator opens a block; a text search marks a closed block's header

**Depends on:** T1

**Files:**
- Modify: `cmd/agentop/tui/events_blocks.go` (`subagentBlock`, `headerText`, `blockOpen`, `collectSubagentBlocks`, `toggleSubagentBlock`)
- Modify: `cmd/agentop/tui/events_pane.go` (the header branch of the row loop in `buildEventsRows`, about lines 578-603)
- Modify: `cmd/agentop/tui/timeline_pane.go:592` (`blockOpen` call)
- Modify: `cmd/agentop/tui/cost_aside_test.go:226,231` (`headerText` calls get the new argument `0`)
- Test: `cmd/agentop/tui/events_blocks_test.go`

**Interfaces:**
- Consumes: `table.RowMatches` (T1).
- Produces (T4 uses these):
  - `subagentBlock.members []eventRow` — `cc.row` of each member, in `rows` order, set by `collectSubagentBlocks`.
  - `subagentBlock.open bool` — what this build shows for the block, set where the header is emitted.
  - `func (b *subagentBlock) headerText(label string, open bool, matches int) string` — `matches > 0` appends `" · 1 match"` or `" · N matches"` (D2).
  - `func (m *model) blockOpen(id string, subtask bool) bool` — `subagentOpen[id]` when set, else `subtask`.
  - A hook for T4 in the header branch: a local `hidden := 0` that the text rule fills; T4 adds the details-mode branch (D4) at the same place.

- [ ] **Step 1: Write the failing tests** in `events_blocks_test.go` (fixture `blockEvents()`, `newBlockModel(t, ...)`; every row's Host is `"ete"`):
  - `TestBlocks_EnterTogglesDuringTextSearch`: `m.search = map[paneID]string{paneEvents: "ete"}`, rebuild; rows == 4. Cursor 1, `toggleSubagentBlock()` → rows == 5 and `Rows()[1][0]` has `"▾─"`. Again → rows == 4 and `"▸─"`.
  - Rename `TestBlocks_SearchExpandsCollapsedBlocks` to `TestBlocks_SearchKeepsTheLayout`: with `"ete"` live, rows == 4 (was 6).
  - `TestBlocks_HiddenMatchMarksTheHeader`: `"ete"` live; header at 1 text ends with `" · 1 match"`; `slices.Contains(m.eventsTbl.Matches(), 1)`; cursor 0, step `n` with `m.searchStep(paneEvents, true)` → cursor 1.
  - `TestBlocks_OpenBlockMatchesRowByRow`: open a1 (cursor 1, toggle), `"ete"` live; header text has no `"match"`; `Matches()` holds 2 (the member) and does not hold 1.
  - `TestBlocks_HeaderOwnTextMatchKeepsSpans`: query `"$0.10"`; the build's `full[1]` (read through `m.buildEventsRows(m.events["s"], eventsLayout{}).full[1]`) has `Marked == false`, and `Matches()` holds 1.
  - `TestBlocks_NoQueryNoHiddenRender`: no query; header text has no `"match"`; `len(m.visibleRows) == 4`.
  - `TestBlocks_QueryMatchingTheCountSuffix` (Review Focus 1): query `"match"`; header at 1 is in `Matches()` and its `full` entry is not `Marked`.
  - `TestBlocks_HiddenToolRowsCount` (Review Focus 2): give a1's response a seq and set `m.timeline` so `toolsOf` returns two tool rows whose name holds `"zzq"`; query `"zzq"`; header text ends with `" · 2 matches"`. Set tools as `events_tool_rows_test.go:419` does: `m.timeline.session, m.timeline.tl, m.timeline.tools = "s", tl, indexTools(tl)`.
  - In `TestEventsBlocks_BobSubagentsAndSubtask`, add (Review Focus 3): with a query live, Enter on the subtask header closes it, and a second `rebuildEventsTable()` keeps it closed.
  - `TestBlocks_RevealOpensACollapsedBlock` stays as it is and must pass.
- [ ] **Step 2: Run** `cd cmd/agentop && GOWORK=off go test ./tui/ -run 'TestBlocks|TestEventsBlocks'` — expect the new tests to FAIL (and a compile failure for the changed signatures once Step 3 starts).
- [ ] **Step 3: Implement.**
  - `blockOpen(id, subtask)`; drop the search arm and its comment sentence. Update the callers in `toggleSubagentBlock` and `timeline_pane.go:592`.
  - `collectSubagentBlocks`: `b.members = append(b.members, cc.row)`.
  - Header branch: `open := l.whole || m.blockOpen(b.id, b.subtask)`; `b.open = open`. When `q != "" && !open && !m.searchDetails`: for each `mj` in `b.rows`, `n0 := len(rows)`, `renderEventRow(mj)`, add to `hidden` the count of `k` in `n0..len(rows)-1` where `table.RowMatches(rows[k], full[k], q)`, then truncate `rows`, `m.visibleRows` and `full` to `n0` (D1). Emit the header after the count is known: `text := b.headerText(label, open, hidden)`; the header `SearchRow` is `{Cells: []string{text}, Marked: hidden > 0 && !table.RowMatches(table.Row{text}, table.SearchRow{Cells: []string{text}}, q)}` (D3).
  - Note: the header row is appended after the scratch render, so `m.headerRows[len(rows)-1]` still names the header.
- [ ] **Step 4: Run** the Step 2 command — PASS. Then `GOWORK=off go test ./tui/` — PASS.
- [ ] **Step 5: Mutation check:** put `if searching { return true }` back (with the parameter); see `TestBlocks_EnterTogglesDuringTextSearch` fail. Remove the `Marked` term; see `TestBlocks_HiddenMatchMarksTheHeader` fail. Revert both.
- [ ] **Step 6: Commit** `git commit -s`: `agentop: Let Enter toggle a subagent block during a search`.

## Task T3: Header pin

**Depends on:** T2 (it changes the header `visibleRows` append that T2 changes)

**Files:**
- Modify: `cmd/agentop/tui/events_pane.go` (`eventKey`, `pinKeyOf`, `findByKey`, `eventRow`, the header's `m.visibleRows = append(m.visibleRows, eventRow{})` in the header branch)
- Test: `cmd/agentop/tui/events_blocks_test.go`

**Interfaces:**
- Produces: `eventRow.header string` (the subagent id, set only on a header's entry); `eventKey.block string`. `pinKeyOf(er)` returns `eventKey{block: er.header}` when `er.header != ""`. `findByKey(rows, k)` with `k.block != ""` returns the index of the row with `header == k.block`, else -1 (D6).

- [ ] **Step 1: Write the failing tests:**
  - `TestBlocks_HeaderPinSurvivesRowsAbove`: `newBlockModel(t, blockEvents())`; cursor 3 (a2's header); `m.selectedEventKey = m.selectedPinKey()`; prepend one main-conversation request event (RequestID `"m0"`, earlier `At`) to `m.events["s"]`; rebuild; `m.headerRows[m.eventsTbl.Cursor()].id == "a2"`. Fails today because the header key is zero.
  - `TestBlocks_HeaderPinUnderASortClamps` (Review Focus 4): pin a header as above, then `m.sortCol = colDuration`, rebuild; no panic, `m.selectedEventKey == (eventKey{})`.
- [ ] **Step 2: Run** `cd cmd/agentop && GOWORK=off go test ./tui/ -run TestBlocks_HeaderPin` — FAIL.
- [ ] **Step 3: Implement** the fields and the two branches; set `eventRow{header: b.id}` for the header entry.
- [ ] **Step 4: Run** the Step 2 command and `GOWORK=off go test ./tui/` — PASS.
- [ ] **Step 5: Mutation check:** make `pinKeyOf` ignore `header`; see `TestBlocks_HeaderPinSurvivesRowsAbove` fail. Revert.
- [ ] **Step 6: Commit** `git commit -s`: `agentop: Keep the cursor on a block header through rebuilds`.

## Task T4: Details search sees closed blocks

**Depends on:** T2

**Files:**
- Modify: `cmd/agentop/tui/search_details.go` (`sendDetailSearch`, `applyDetailSearch`, `detailMatchRows`, `detailMarks`, `detailSearchStale`, `detailNewRows`)
- Modify: `cmd/agentop/tui/events_pane.go` (the header branch: the details-mode count, D4)
- Test: `cmd/agentop/tui/search_details_test.go`

**Interfaces:**
- Consumes: `subagentBlock.members`, `subagentBlock.open`, `headerText(label, open, matches)`, the `hidden` count in the header branch (T2).
- Produces: in `search_details.go`,
  ```go
  // searchedRow is a row the details search checks; at is its index in the table, which for a
  // member of a closed block is its header's index.
  type searchedRow struct { row eventRow; at int }
  func (m *model) searchedRows() []searchedRow
  ```
  `searchedRows` walks `m.visibleRows` in order; for each index `i`, it appends `{m.visibleRows[i], i}`, and when `m.headerRows[i]` is a block with `!b.open`, it also appends `{r, i}` for each `r` in `b.members`. Output is ascending by `at`.
- `detailMatchRows` and `detailNewRows` return ascending indexes with no duplicates (D7). `detailMarks` marks index `at` when any row there is a hit. `sendDetailSearch` copies the rows from `searchedRows()`. `detailSearchStale` walks `searchedRows()`.
- Header branch, details mode: when `q != "" && !open && m.searchDetails`, and the answer is ready for `q` (`d != nil && d.state == searchReady && d.query == q`), `hidden` is the count of members with `d.hits[keyOf(r.event)]`.
- `applyDetailSearch` calls `m.rebuildEventsTable()` in place of `m.eventsTbl.SetSearch(...)` (D5).

- [ ] **Step 1: Write the failing tests** in `search_details_test.go`, with the fake client the existing `TestDetailSearch_*` tests use and the `blockEvents()` fixture (give each event a distinct `Seq`):
  - `TestDetailSearch_EnterTogglesABlock`: box on, a ready answer; cursor on a1's header; `toggleSubagentBlock()` → rows 5; again → rows 4.
  - `TestDetailSearch_HitInAClosedBlockMarksTheHeader`: the proxy answers a1's response seq; after the answer, `detailMarks()[1].Marked`, header text ends with `" · 1 match"`, `detailMatchRows()` == `[]int{1}`.
  - `TestDetailSearch_OpenBlockStopsOnTheMember` (Review Focus 5): as above, then open a1; `detailMatchRows()` == `[]int{2}`.
  - `TestDetailSearch_NewRowInAClosedBlock`: after a ready answer, append a new a1 event with a seq above `d.last["s"]`; rebuild; `detailNewRows()` holds 1 (the header). An a1 event with a seq below `d.oldest["s"]` makes `detailSearchStale()` true.
  - `TestDetailSearch_SentRowsIncludeHiddenMembers`: run the `tea.Cmd` from `sendDetailSearch`; the answer's `hits` holds `keyOf` of a1's event.
- [ ] **Step 2: Run** `cd cmd/agentop && GOWORK=off go test ./tui/ -run TestDetailSearch` — the new tests FAIL.
- [ ] **Step 3: Implement** `searchedRows` and the changes above.
- [ ] **Step 4: Run** the Step 2 command and `GOWORK=off go test ./tui/` — PASS.
- [ ] **Step 5: Mutation check:** make `searchedRows` return only the drawn rows; see `TestDetailSearch_HitInAClosedBlockMarksTheHeader` fail. Revert.
- [ ] **Step 6: Commit** `git commit -s`: `agentop: Find details matches in closed subagent blocks`.

## Task T5: README

**Depends on:** none

**Files:**
- Modify: `cmd/agentop/README.md:590-591`

- [ ] **Step 1:** Replace the sentence "A search opens every block, so a match inside a collapsed one is findable." with text that says: a search does not open or close a block; `Enter` toggles a block at all times; a closed block that holds matches shows the count on its header (`· N matches`), and `n`/`N` stop on that header; `Enter` opens it, and then `n` goes on to the matches inside. Say that this applies to the text search and to the details search. Write it in ASD-STE100 Simplified Technical English.
- [ ] **Step 2: Commit** `git commit -s`: `docs: Describe how a search treats closed subagent blocks`.

## PRs

| PR | Title | Parent | Tasks | estLines |
|---|---|---|---|---|
| P1 | `Fix: Let Enter toggle a subagent block during a search` | "" | T1, T2, T3, T4, T5 | 640 |

Estimates (counted lines, tests included): T1 60, T2 260, T3 80, T4 225, T5 15. The total is under 2000, so one PR.

## Gate

From the worktree root:

```sh
(cd cmd/agentop && GOWORK=off go vet ./... && test -z "$(gofmt -l .)") \
&& scripts/dev/go-test-shards.sh -race cmd/agentop/tui \
&& (cd cmd/agentop && GOWORK=off go test -race ./tui/table/) \
&& (cd cmd/cortex && GOWORK=off go vet ./... && GOWORK=off go build ./... && GOWORK=off go test -short ./...) \
&& pre-commit run --from-ref df15b4595b35eee66df9415328d7445fbdd83712 --to-ref HEAD
```

## For a human after review

None. This change has no step outside the repository.

## Plan review notes

- Gate check on the unchanged base: `go vet ./...` and `gofmt -l .` in `cmd/agentop`, and `go vet ./...` in `cmd/cortex`, all pass. No change to the gate.
- T3 and T4 both edit the header branch of `buildEventsRows` in `events_pane.go` (T3: the header `visibleRows` entry; T4: the details-mode `hidden` count). Neither uses the other's code, so neither depends on the other. Expect a small merge in that branch.
