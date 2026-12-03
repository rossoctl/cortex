# DURATION Sort by the Longest Row of a Group: Implementation Plan (#2202)

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** On a DURATION sort of the events table, rank each exchange by the largest DURATION of the exchange and its tool rows. Mark the tool cell that sets the key.

**Architecture:** A new method `toolRow.duration(now)` gives the numeric value that the DURATION cell shows. `durationCell` uses it. The rebuild loop in `rebuildEventsTable` gives each group the largest value as its `rowKey.val`. It sets a new `eventRow.keyMark` flag on the tool row that sets the key. `eventRowKinds` turns that flag into a new row kind, and `eventCellStyle` draws the DURATION cell of that kind bold.

**Tech Stack:** Go, bubbletea, lipgloss v1.1.0, the local table fork in `cmd/agentop/tui/table`.

**Spec:** https://github.com/rossoctl/cortex/issues/2202 (the issue body has rules 1 to 9 and the test list).

## Global Constraints

- All rows of a group keep the exchange index `j` of the exchange as `rowKey.exchange`. Do not change `sortEventRows`.
- Only the DURATION column (`colDuration`) uses the group key. All other columns stay as they are.
- Each row shows its own DURATION cell text, as now. The mark adds no glyph and does not change cell text or width.
- `TestToolRows_EverySortKeepsToolsUnderTheirExchange` must pass with no change.
- Log with `log/slog` (no logging is expected in this change).

## Decisions (made by the planner)

1. **Tool value (rule 2):** `func (t toolRow) duration(now time.Time) time.Duration` in `cmd/agentop/tui/tool_rows.go`. Order of cases is the same as `durationCell`: `End == nil` gives `now.Sub(t.Start)`. `Lost` gives `0`. Else `t.End.Sub(t.Start)`. `Parallel` does not change the value. `durationCell` calls `t.duration(now)` for both the running and the completed text, so the cell and the key cannot be different.
2. **Imported exchange:** if `cc.row.event.Imported()`, the tool DURATION cell shows `importedNA`, so its tools add no value to the key. Reason: rule 2 says the value is what the cell shows.
3. **Strict comparison:** a tool replaces the key only when `key.less(toolValue)` is true. This gives rule 9: a tie between the exchange and a tool keeps the exchange (no mark), and a tie between two tools gives the mark to the first tool in timeline order.
4. **Mark state:** add `keyMark bool` to `eventRow` (in `events_pane.go`, next to `quiet`). Reason: `sortEventRows` moves `m.visibleRows` with the rows, so the flag moves with its row, as `quiet` does. Set it only when `sortCol.id == colDuration`. In arrival order (`sortCol == nil`) and on every other column it stays false.
5. **Row kind:** add `eventRowToolKey` to the `eventRowKind` constants in `events_columns.go`. `eventRowKinds` returns it for `vr.tool != nil && vr.keyMark`. In `eventCellStyle`, treat `eventRowToolKey` as `eventRowTool` for all columns, except for the DURATION cell: a completed tool gets `styleAccentBold`, a running tool (`⋯` prefix) gets `styleWarn.Bold(true)`. Reason: the running ink is live state and must stay; bold is the mark.
6. **NO_COLOR:** under `NO_COLOR`, lipgloss v1.1.0 selects the `termenv.Ascii` profile, and `termenv.Style.Styled` returns plain text for that profile. Thus no cell style, bold included, shows under `NO_COLOR` in agentop. The selected row has the same limit. This plan does not bypass lipgloss to write raw SGR bytes. Reason: the table cuts cells to width with runewidth before it styles them, and escape bytes in a cell break that cut and the plain-text invariant tests. The gap goes to "For a human after review".

## Review Focus

1. A running tool that sets the key: the cell keeps its warn ink and is bold. Test: `TestEventsCellStyles_KeyMarkRunningTool`.
2. An exchange with two tools of equal duration, both above the exchange: only the first tool gets the mark. Test: in `TestToolRows_KeyMark`.
3. A lost tool with a long `End − Start`: it must not move its group and must not get the mark. Test: `TestToolRows_SortByDurationLostTool`.
4. The timeline is for a different session: no tool rows, the key is the exchange's own value. This is covered by the existing `toolsOf` nil path; `TestToolRows_EverySortKeepsToolsUnderTheirExchange` stays unchanged.
5. DURATION▲: the group with the shortest longest row comes first. Test: `TestToolRows_SortByDurationAscending`.

---

### Task T1: Group key and key mark on a DURATION sort

**Depends on:** none

**Files:**
- Modify: `cmd/agentop/tui/tool_rows.go` (add `duration`, change `durationCell`)
- Modify: `cmd/agentop/tui/events_pane.go` (`eventRow.keyMark`, the key loop near the comment "The exchange's tool rows take its key", `eventRowKinds`)
- Modify: `cmd/agentop/tui/events_columns.go` (`eventRowToolKey`, `eventCellStyle`)
- Test: `cmd/agentop/tui/events_tool_rows_test.go`, `cmd/agentop/tui/events_cell_styles_test.go`

**Interfaces:**
- Produces: `func (t toolRow) duration(now time.Time) time.Duration`; `eventRow.keyMark bool`; `eventRowToolKey eventRowKind`.

Test helpers that exist: `trExchange(n, at, sub)`, `trTool(seq, id, name, start, end, preview)` (end < 0: running), `toolRowsModel(t, events, tl)` (clock at 100s, set `m.now` to change it), `toolRowAt`, `toolCell`, `colPos`, `withProfile`, `assertLastInk`, `inkBefore`. In `trExchange(n, ...)` the response is `events[2n-1]` with seq `2n`.

- [ ] **Step 1: Change `TestToolRows_SortByDuration`**

Same fixture as now (exchange 1 at 10s, exchange 2 at 20s, `events[3].Duration = 4.4s`, running tool `long` of seq 2 from 62s, clock 100s, `colDuration` desc). New assertions: row 0 is exchange 1 (`exchangeResp(m.visibleRows[0]).Seq == 2`), the tool `long` is row 1 with `#` cell `┗⚒`, row 2 is exchange 2 (resp seq 4). Message: "the 38s tool and its 2s exchange must be above the 4.4s exchange".

- [ ] **Step 2: Add tests in `events_tool_rows_test.go`**

- `TestToolRows_SortByDurationRunningToolMovesUp`: exchanges 1 and 2, `events[3].Duration = 4.4s`, running tool of seq 2 from 99s. At clock 100s (1s) exchange 2 is row 0. Set `m.now` to 110s, rebuild: exchange 1 is row 0 and its tool is row 1.
- `TestToolRows_SortByDurationLostTool`: same exchanges, tool of seq 2 from 20s to 80s with `Lost: true`. On DURATION▼ exchange 2 stays row 0. The lost tool row has no key mark (`!m.visibleRows[i].keyMark`).
- `TestToolRows_SortByDurationAscending`: exchanges 1, 2 and 3 with own durations 2s, 4.4s, 3s; a completed 38s tool on seq 2. DURATION▲ order of exchange rows by resp seq: 6, 4, 2.
- `TestToolRows_SortByCostIgnoresTools`: same fixture as Step 1, sort `colCost` desc. The order is the same as on `main` with no tool rows: compare exchange order with a model that has `tl` nil.
- `TestToolRows_KeyMark`: table-driven, check `keyMark` on each tool row:
  - a tool longer than its exchange: that tool has the mark;
  - a tool equal to its exchange (completed tool of exactly 2s): no mark;
  - two tools of equal duration, both longer than the exchange: only the first (Pos 0) has the mark;
  - the same fixture sorted by `colCost` desc: no mark;
  - the same fixture in arrival order (`m.sortCol = ""`): no mark.

- [ ] **Step 3: Add tests in `events_cell_styles_test.go`**

- `TestEventsCellStyles_KeyMark`: `withProfile(t, termenv.TrueColor)`, DURATION▼, a completed tool that sets the key. The SGR before its DURATION text has bold (`;1` or `[1`) and `fgSGR(colorAccent)`. A second exchange's tool that does not set the key keeps muted ink and no bold.
- `TestEventsCellStyles_KeyMarkRunningTool`: a running tool that sets the key. Its `⋯` cell has warn ink and bold.
- `TestEventsCellStyles_KeyMarkPlainInvariant`: call `assertPlainInvariant` on `m.eventsTbl.View()` for a DURATION▼ model with a marked tool. This shows the mark changes no text and no width.

- [ ] **Step 4: Run the tests and see them fail**

Run: `cd cmd/agentop && GOWORK=off go test ./tui -run 'TestToolRows_|TestEventsCellStyles_KeyMark' -count=1`
Expected: FAIL in the new and changed tests (compile errors for `keyMark` count as fail).

- [ ] **Step 5: Implement**

1. `tool_rows.go`: add `duration` (Decision 1). Make `durationCell` use it.
2. `events_pane.go`: add `keyMark` to `eventRow`. In the `if sortCol != nil` block after `ts := renderEventRow(j)`, when `sortCol.id == colDuration` and `!cc.row.event.Imported()`, walk `ts` in order. If `k.val.less(numKey(ts[i].duration(now)))`, set `k.val` to that value and keep `i` as the mark index. After the walk, set `m.visibleRows[len(m.visibleRows)-len(ts)+mark].keyMark = true` when a mark index exists. Update the comment above the block: the key of a group is the largest DURATION of its rows on the DURATION column (#2202), and the exchange's own key on every other column.
3. `eventRowKinds`: `vr.tool != nil && vr.keyMark` gives `eventRowToolKey`.
4. `events_columns.go`: add `eventRowToolKey` after `eventRowQuiet` with a one-line comment. In `eventCellStyle` apply Decision 5.

- [ ] **Step 6: Run the tests and see them pass**

Run: `cd cmd/agentop && GOWORK=off go test ./tui -count=1`
Expected: PASS, `TestToolRows_EverySortKeepsToolsUnderTheirExchange` included and unchanged.

- [ ] **Step 7: Mutation check**

Remove the tool walk (put back the exchange-only key). Run `TestToolRows_SortByDuration`. Expected: FAIL. Restore the walk.

- [ ] **Step 8: Commit**

`git -C <worktree> commit -s` with title `Feat: Rank a DURATION sort by the longest row of each exchange group` and the trailer `Assisted-By: Claude (Anthropic AI) <noreply@anthropic.com>`.

### Task T2: README text for the new DURATION rule

**Depends on:** none

**Files:**
- Modify: `cmd/agentop/README.md` (the paragraph that starts "Each tool call has its own row under the exchange", lines 517 to 521 on the base)

- [ ] **Step 1: Replace the sentence**

Replace "A sort orders the exchanges, and the tool rows stay under their exchange: a long tool does not move its exchange up a DURATION sort." with text that states these facts:
- A sort orders the exchanges, and the tool rows stay under their exchange.
- On DURATION, an exchange ranks by the longest DURATION of the exchange and its tool rows. A running tool counts with its time so far. A lost tool counts as 0. The `run` and `bg` spans do not count.
- When a tool row sets the rank of its exchange, its DURATION cell is bold.
- Other columns rank by the exchange's own value.

- [ ] **Step 2: Commit**

`git -C <worktree> commit -s`, title `Docs: Say how a DURATION sort ranks an exchange with its tools`, trailer as in T1.

## PRs

| PR | Title | Parent | Tasks | estLines |
|---|---|---|---|---|
| P1 | `Feat: agentop — A DURATION sort ranks an exchange with its longest tool` | "" | T1, T2 | 330 |

Estimate: T1 code about 50 lines, T1 tests about 270 lines, T2 about 10 lines. Total about 330, so one PR.

## Gate

From the worktree root:

```sh
(cd cmd/agentop && GOWORK=off go vet ./... && test -z "$(gofmt -l tui)") && scripts/dev/go-test-shards.sh -race cmd/agentop/tui && (cd cmd/cortex && GOWORK=off go build ./...) && pre-commit run --from-ref d5eaaa5c23467a6cb158f17aa17c7986a718c057 --to-ref HEAD
```

Reviewer check (2026-12-03, on base `d5eaaa5c2`): `GOWORK=off go vet ./...` and `gofmt -l tui`, both from `cmd/agentop`, pass with no change to how they are called. The test, build and pre-commit steps were not run here.

## For a human after review

Needs: T1.

1. **NO_COLOR and bold.** Rule 9 of #2202 says the mark must show under `NO_COLOR`. lipgloss v1.1.0 maps `NO_COLOR` to the Ascii profile and draws no bold there, so the mark does not show (Decision 6). The selected row has the same limit (see the comment above `tableStyles` in `cmd/agentop/tui/styles.go`, which says the row stays bold). Decide whether agentop must keep bold under `NO_COLOR` for all panes. If yes, open an issue for it.
2. **Live check.** Run `agentop` on a real session with long tools. Sort by DURATION (`s` on the column). Make sure that the slowest tool and its exchange are at the top, and that its DURATION cell is bold. This uses the shared proxy on `:47600`, so do not restart it.
3. Close #1808 as replaced by #2202 when the PR merges.
