# `agentop report`: the sessions and events panes as plain text — design

Status: **draft**.
Date: 2026-12-02.
Issue: none yet.
Background: #1116 and #1372 (the drilled-in screen says the spend band is ALL SESSIONS, and
shows the session's own cost nowhere), #1681 (one row per exchange), #1776 (tool rows),
#865 (column sort), #1047 (subagent blocks), #2292 (`agentop import` is not the inverse of
`agentop export`).

Requirements R1–R26 are numbered so review and the PRs that implement them can cite them. A
requirement says what the system does once built. Nothing here is merged.

## 1. Goal

Print the TUI's sessions pane and its session events pane as plain text, from the same
session API calls the TUI makes, with no terminal. The use is a report to save, diff, paste
into an issue, or read later.

Today the nearest commands fall short. `agentop cost --by session` covers at most 6 hours,
because only the in-memory ring knows sessions. `agentop export` writes NDJSON records with
no cost, no savings, no plugin actions and no titles. A `jq` script over
`/v1/sessions?archived=true` reproduces part of the sessions table, but not the TUI's titles,
markers or cell formats.

## 2. Decisions already made

| Decision | Reason |
|---|---|
| Live API only. No file input | An export record carries no cost, savings, plugin actions or title (`core/sessionexport`). A report built from one could not resemble the TUI |
| `--session`, not `--sessionid` | Matches `agentop export --session` |
| UPDATED is exactly the TUI's cell | The report resembles the TUI. R18 makes a saved report readable later |
| Tool rows on by default. `--no-tools` turns them off | The TUI shows them. `--no-record` on `agentop exec` is the precedent for a `--no-` flag |
| Output never truncates, has no color, needs no terminal, and reuses the TUI's code | Requirements of the request. §5 says how |

## 3. Commands

```
agentop report sessions [--endpoint URL] [--agent NAME] [--skip-claude-metadata]
agentop report events   [--endpoint URL] --session ID [--columns LIST] [--sort COLUMN[:asc|:desc]]
                        [--no-tools] [--skip-claude-metadata]
```

**R1.** `agentop report` with no action, or with an unknown one, prints its usage on stderr
and exits 2, like `agentop script` and `agentop service`.

**R2.** `--endpoint` defaults to the local Cortex (`localSessionEndpoint`). When none is
configured, the error text is the one `agentop cost` and `agentop export` print.

**R3.** A flag or argument error exits 2. A failed request, or a session that does not
exist, exits 1. A report with no rows exits 0.

## 4. Data

**R4.** `report sessions` reads `GET /v1/sessions?archived=true`
(`apiclient.ListSessionsArchived`), the list the sessions pane reads. Plain `/v1/sessions`
lists only the sessions still in memory.

**R5.** Titles follow the TUI's rule. The report loads `~/.cortex/session-metadata.json` and
runs the Claude Code title harvest that `agentop observe` runs (`claudeHarvester`), and waits
for it. That costs about 0.7s on a large `~/.claude`. `--skip-claude-metadata` skips the
harvest, as it does for `observe`. Titles the proxy serves still apply.

**R6.** `--agent NAME` lists the sessions the TUI lists under that agent scope. It goes
through the same predicate (`sessionListed`), so the report and the pane cannot disagree.
When nothing matches, the body is the TUI's own empty-state sentence ("No session belongs to
NAME.").

**R7.** `report events` reads every event of the session. The first request is
`GET /v1/sessions/{id}?view=summary&limit=2000` (`apiclient.GetSessionPage`). Each later
request adds `&before=<oldest seq so far>`. Paging stops when a page comes back empty or the
count reaches the view's `totalEvents`. The TUI loads only the newest 2,000 events and pages
older ones on demand. A report has no demand to wait for.

**R8.** `--session` takes a full session id, or a unique suffix of one, such as the
8 characters the TUI's SESSION column shows. The suffix is resolved against the R4 list. An
ambiguous suffix exits 2 and lists the matching ids. No match exits 1.

**R9.** Tool rows come from `GET /v1/sessions/{id}/timeline` (`apiclient.GetTimeline`), the
source of the TUI's tool rows (#1776). With `--no-tools` the report makes no timeline
request. When the timeline request fails, the report prints the events without tool rows and
says so in one line on stderr.

## 5. Rendering

**R10.** The renderer lives in package `tui`, in `report.go` and `report_table.go`.
`cmd/agentop/cmd_report.go` parses flags and calls it. The column catalog (`eventColumns`)
and the cell formatters are unexported in `tui`. Any other package would have to copy them,
or export dozens of helpers.

**R11.** The report fills a `model` with the API data, the agent scope, the sort column and
the column selection, and starts no `tea.Program`.

**R12.** Sessions rows are built by one function that both the pane and the report call. It
is the per-session loop body of `rebuildSessionsTable`, moved out. For each cell it returns
the fitted form and the full form. The pane already computes the full form of every cell for
`/` search (`rowBuilder.cut`). The report prints the full forms. Folded figures, pending
buckets last, cached-only rows, and the `(*)`, `↳` and `cached` markers come with it.

**R13.** Events rows are built by one function that both the pane and the report call. It is
the front half of `rebuildEventsTable`, moved out: `buildEventRows`, `computeEventPairs`,
`mergeExchanges`, the cell contexts, subagent blocks, tool rows and the sort. The pane then
fits the rows to the terminal. The report prints each column's whole value: the column's
`full` function where it has one, else its `cell`.

**R14.** The moves in R12 and R13 change no pane behavior. Every existing `tui` test passes
unchanged.

**R15.** The table is plain text:

- Each column is as wide as its widest cell, measured with `lipgloss.Width`, never `len`.
- Two spaces separate columns. Lines carry no trailing spaces.
- A column the TUI right-aligns is right-aligned here, header included. For events that is
  the column's `rightAlign` field.
- No box, no zebra stripe, no ANSI escape sequence, and no lookup of a terminal width.

**R16.** CTX(1M) keeps its declared width of 7. Given unlimited room, `contextGauge` would draw
a bar 65,536 characters wide (`noLimit`).

**R17.** UPDATED is `relTime(now, s.UpdatedAt)`, the TUI's cell. `now` is the moment the
report read the list, so every row is relative to one instant.

**R18.** The first line names the report, the way the TUI's title bar names its pane, and ends
with the local time the report read its data. That time is what a saved report's "2h ago" is
relative to.

- Sessions: `agentop · <endpoint> · sessions`, then the TUI's agent scope suffix, then the
  time.
- Events: the text `sessionHeader` builds (label, `under <parent>`, `not recorded`), not
  clipped, then `SESSION <lifetime cost>`, then the time. The cost is the sessions pane's
  COST cell for that session. It is the figure #1116 found missing on the drilled-in screen.

## 6. Columns and sort

**R19.** `report sessions` prints the pane's columns in the pane's order: SESSION, TITLE,
AGENT, SERVER, UPDATED, EVENTS, TOKENS, COST, SAVED, UNITS, CTX(1M). AGENT, SERVER and UNITS
appear under the pane's conditions (for example, AGENT only when the list holds two agents),
without the conditions about terminal width. COST and SAVED always appear. SESSION is the
full id.

**R20.** `report events --columns LIST` takes a comma-separated list of the catalog's column
names: `#`, TIME, DIR, ACTION, PLUGIN, METHOD, STATUS, DURATION, BYTES, TOKENS, COST, HOST.
Names are case-insensitive. Columns print in the order given. Without the flag, the columns
are the catalog's `defaultOn` set, in catalog order. An unknown name exits 2 and lists the
valid names.

**R21.** `--columns list` prints each column name with the description the TUI's column
picker shows (`eventColumn.desc`), then exits 0.

**R22.** `--sort COLUMN` orders rows by that column's `sortKey`, so DURATION sorts as a
duration and not as text (#865). The default direction is ascending. `:desc` reverses it.
Ties keep arrival order. `#` cannot be sorted on, because its order is the arrival order;
asking for it exits 2. Without `--sort`, rows print in arrival order.

**R23.** In arrival order, each subagent block prints expanded, under its header row (#1047).
A report has no key to open a collapsed block. Under `--sort`, rows print flat with no
headers, as the pane does.

**R24.** An imported exchange shows `n/a` in the columns only the proxy measures, as the pane
does (`proxyOnly`).

## 7. Differences from the TUI, on purpose

| Difference | Reason |
|---|---|
| Nothing is clipped and no column is dropped: full ids, titles, hosts, plugin and model names | Never truncate |
| Subagent blocks print expanded | R23 |
| The events header carries the session's lifetime cost | R18 |
| No spend band and no spend drawer | Their figures cover the whole proxy, not the rows below them. `agentop cost` reports them |
| No color | Plain text for files and pipes |

## 8. Privacy

A title is derived from prompt text (`docs/session-export.md`, "A title is user content"). A
sessions report therefore carries prompt text, as the TUI's screen does. `cmd/agentop/README.md`
says so where it documents the command. The events report prints no content: its columns are
the pane's, and no pane column shows a prompt or a completion.

## 9. Testing

**R25.** Parity tests hold the report to the pane. For a fixture session list and a fixture
event list, every report cell equals the pane's full (search) cell for the same row and
column. Each test is mutation-checked: change a formatter on one path only, and the test fails.

**R26.** The other tests:

- Output contains no ESC byte.
- A 200-character title and a long host print whole.
- Paging: an `httptest` server holding more than 2,000 events returns all of them, in order,
  with none repeated.
- `--no-tools` makes no timeline request.
- Flag errors: an unknown column, `--sort '#'`, an ambiguous suffix, and `--session` missing
  from `report events`.
- UPDATED uses an injected clock, not the wall clock (CONTRIBUTING.md, "Tests and time").

## 10. Not in scope

- `--json`. The session API already returns JSON.
- A mode that keeps the report updating.
- One report across several proxies.
- File input (§2).
- `--columns` and `--sort` for `report sessions`. They can follow the events forms later.
- A flag to print subagent blocks collapsed.

## 11. Files

| File | Change |
|---|---|
| `cmd/agentop/cmd_report.go`, `cmd_report_test.go` | New: flags, endpoint, exit codes |
| `cmd/agentop/tui/report.go`, `report_table.go`, and their tests | New: the headless model and the table writer |
| `cmd/agentop/tui/sessions_pane.go` | R12: the row function moved out |
| `cmd/agentop/tui/events_pane.go` | R13: the row function moved out |
| `cmd/agentop/main.go` | Dispatch and the `agentop --help` line |
| `cmd/agentop/README.md`, `docs/using-agentop.md` | The command, and §8's note |
