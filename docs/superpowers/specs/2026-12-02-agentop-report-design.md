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
request adds `&before=<seq>`, where `<seq>` is the lowest Seq among the session's own events
received so far. The TUI loads only the newest 2,000 events and pages older ones on demand. A
report has no demand to wait for.

Paging stops at the first of these:

- A page holds an event whose Seq is at or below the latest page's `oldestSeq`, the oldest
  event the session still holds. This is the TUI's test (`oldest <= st.serverOldest`,
  `paging.go`). A view with no `oldestSeq` already starts at that event, so its page is the
  last.
- A page comes back empty.
- An event carries Seq 0. The proxy predates Seq, and `before=0` would return the newest page
  again. The report prints the events it has and says on stderr that it could not page back,
  where the TUI refuses to page ("this proxy is too old to page back").

Paging never stops on a count. `core/model/session.go` says why at `OldestSeq`: eviction and
the pinned intent make `totalEvents` a poor guide to how far back the store can go, and a
client comparing counts asks for pages the store cannot produce.

After the last page, the report merges in the calls of every pending bucket linked into the
session (`linkedInto`, `fetchLinked`, `mergeLinked`). The TUI does the same in `snapshotCmd`
and `olderPageCmd`. The report merges once, after paging, because it then holds the whole
session: every linked call falls inside it, and the merged list is the one the pane holds
once it has paged to the start. Linked calls carry their bucket's Seq numbering, which is why
the cursor counts only the session's own events. `linkedInto` reads the R4 list, which R8
fetches already. `fetchLinked` reads at most each bucket's newest 500 calls
(`linkedEventsCap`), as it does for the pane. The R18 header's cost includes the folded
buckets (`foldedFigures`), so the header and the rows count the same calls.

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
is the per-session loop body of `rebuildSessionsTable`, moved out. Folded figures, pending
buckets last, cached-only rows, and the `(*)`, `↳` and `cached` markers come with it.

The function builds rows two ways. For the pane it builds what it builds today: cells fitted
and padded to the terminal, plus the full forms that `/` search reads (`rowBuilder`). For the
report it builds every row whole:

- Each cell is its whole, unpadded value. A cell the pane cuts (`rowBuilder.cut`) gives its
  full form. A cell the pane draws whole (`rowBuilder.cell`: UPDATED, EVENTS, TOKENS,
  CTX(1M)) gives that value. Its search entry is `""`, which `table.SearchRow` documents as
  "already whole", so the search row cannot be the report's source for that cell. The pane
  pads cells to its fitted widths (`padLeft` into `eventsW`, `tokensW` and the rest). That
  padding is not part of the value: R15 aligns the report's columns.
- The whole build takes no terminal width. A column that the pane drops for lack of room
  (`rowBuilder.dropped`) is a cell in its own column, in the pane's order. Built with no
  width, the pane's path would put every column it has no room for in `Dropped`, which keeps
  no column positions.
- SESSION is the session id on every row. For a pending bucket the search reads the bucket's
  agent (`sessionIDSearch`), so two buckets of one agent would print the same SESSION. The id
  is unique, and works as a `--session` value (R8).

**R13.** Events rows are built by one function that both the pane and the report call. It is
the front half of `rebuildEventsTable`, moved out: `buildEventRows`, `computeEventPairs`,
`mergeExchanges`, the cell contexts, subagent blocks, tool rows and the sort. The pane then
fits the rows to the terminal. The report prints each column's whole value: the column's
`full` function where it has one, else its `cell`. Both return the value unpadded
(`eventColumn`). A tool row's preview, a command and its arguments, is in the search row's
dropped text and in no column. The report does not print it (§8).

**R14.** The moves in R12 and R13 change no pane behavior. Every existing `tui` test passes
unchanged.

**R15.** The table is plain text:

- Each column is as wide as its widest cell, measured with `lipgloss.Width`, never `len`.
- Two spaces separate columns. Lines carry no trailing spaces.
- A column the TUI right-aligns is right-aligned here, header included. For events that is
  the column's `rightAlign` field.
- A subagent block's header row (R23) is one line, not a row of cells. It starts at the
  line's first column, prints whole, and counts toward no column's width. The pane holds it
  as a one-cell row (`table.Row{text}`). Measured as a cell, it would widen the first column
  to the header's length.
- No box, no zebra stripe, no ANSI escape sequence, and no lookup of a terminal width.

**R16.** CTX(1M) keeps its declared width of 7. The report passes 7 to `contextGauge`, not a
width fitted to a terminal. Given unlimited room, `contextGauge` would draw a bar 65,536
characters wide (`noLimit`).

**R17.** UPDATED is `relTime(now, s.UpdatedAt)`, the TUI's cell. `now` is the moment the
report read the list, so every row is relative to one instant.

**R18.** The first line names the report, the way the TUI's title bar names its pane, and ends
with the local time the report read its data. That time is what a saved report's "2h ago" is
relative to.

- Sessions: `agentop · <endpoint> · sessions`, then the TUI's agent scope suffix, then the
  time.
- Events: the session's label, `under <parent>` and `not recorded`, as `sessionHeader`
  assembles them, not clipped. Then `SESSION <lifetime cost>`, then the time. The cost is the
  sessions pane's COST cell for that session. It is the figure #1116 found missing on the
  drilled-in screen.

`sessionHeader` cannot give the unclipped text as it stands. It clips the label to `m.width`
less its head and tail, with a floor of 12, so a model with no width cuts every label to 12
columns (`truncLeft`). The part that assembles the label, `under`, `not recorded` and the
scope suffix moves out into its own function (`sessionHeaderParts`), and `sessionHeader`
keeps only the clip. The pane and the report both call the part that moved.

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
The pane's first press on a column sorts descending (`keys.go`), so this is a difference
(§7). Ties keep arrival order. `#` cannot be sorted on, because its order is the arrival
order; asking for it exits 2. Without `--sort`, rows print in the pane's order (R23).

**R23.** Without `--sort`, rows print in the pane's order. That is arrival order, except that
each subagent block's rows print together under the block's header row, where the block's
first row arrived (#1047, `rebuildEventsTable`). For example, if main-conversation events
arrive at times 1 and 3 and a subagent's events at 2 and 4, the report prints 1, the header,
2, 4, then 3. Grouped, a block reads as the subagent's own transcript. At their own times,
its rows would scatter across several main-conversation turns. TIME still shows when each
row happened. `#` counts a block's exchanges from 1, as the pane does.

A report has no key to open a collapsed block, so every block prints expanded. Under
`--sort`, rows print flat with no headers, as the pane does.

**R24.** An imported exchange shows `n/a` in the columns only the proxy measures, as the pane
does (`proxyOnly`).

## 7. Differences from the TUI, on purpose

| Difference | Reason |
|---|---|
| Nothing is clipped and no column is dropped: full ids, titles, hosts, plugin and model names | Never truncate |
| Subagent blocks print expanded | R23 |
| The events header carries the session's lifetime cost | R18 |
| No spend band and no spend drawer | Their figures cover the whole proxy, not the rows below them. `agentop cost` reports them |
| A pending bucket's SESSION is its id, not its agent | Each row's SESSION is unique and works as `--session` (R12) |
| `--sort` defaults to ascending. The pane's first press sorts descending | A flag has no second press to reverse it. Ascending is what `sort(1)` and SQL's `ORDER BY` default to, and `:desc` asks for the other (R22) |
| No color | Plain text for files and pipes |

## 8. Privacy

A title is derived from prompt text (`docs/session-export.md`, "A title is user content").
Both reports carry text derived from prompts, as the TUI's screens do:

- A sessions report prints every session's title.
- An events report's first line carries the session's title. For a named session, the label
  R18 prints is `<title> (<id>)` (`sessionLabel`).
- An events report's subagent header rows name each subagent by its description, where the
  harvest (R5) found one (`subagentLabel`). The description comes from Claude Code's
  `subagents/agent-<id>.meta.json` (`claude.SubagentInfo`): the task that the parent model
  wrote when it started the subagent. `--skip-claude-metadata` leaves it out.

The events report's columns print no content. They are the pane's columns, and none of them
shows a prompt or a completion. A tool row's preview, a command and its arguments, is search
text only, and does not print (R13). `cmd/agentop/README.md` says all of this where it
documents the command.

## 9. Testing

**R25.** Parity tests hold the report to the pane. For a fixture session list and a fixture
event list, the pane is built at a width that drops no column. Every report cell equals the
pane's whole value for the same row and column. That is the pane's full (search) cell where
the pane cut the cell, and, where the search entry is `""`, the pane's drawn cell with its
padding trimmed (R12). SESSION is the one exception: the report prints the id. The event
fixture holds a subagent block, so the parity tests also check the R23 order. Each test is
mutation-checked: change a formatter on one path only, and the test fails.

**R26.** The other tests:

- Output contains no ESC byte.
- A 200-character title and a long host print whole.
- The events report's first line prints a long title whole: `sessionHeader`'s clip does not
  apply (R18).
- A subagent header row longer than the first column does not widen it (R15).
- Paging: an `httptest` server holding more than 2,000 events returns all of them, in order,
  with none repeated. The fixture's `totalEvents` is lower than the number of events it
  holds, so a report that stopped on the count would stop early and fail. A server whose
  events carry Seq 0 gets one request, not a loop (R7).
- Linked buckets: a fixture with a pending bucket folded into the session. The bucket's calls
  appear among the session's events, in time order, and the header's cost counts them (R7).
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
| `cmd/agentop/tui/search_rows.go` | R12: the whole build of `rowBuilder` |
| `cmd/agentop/tui/events_pane.go` | R13: the row function moved out |
| `cmd/agentop/tui/app.go` | R18: `sessionHeaderParts`, moved out of `sessionHeader` |
| `cmd/agentop/main.go` | Dispatch and the `agentop --help` line |
| `cmd/agentop/README.md`, `docs/using-agentop.md` | The command, and §8's note |
