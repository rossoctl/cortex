# `agentop report`: the sessions and events panes as plain text — design

Status: **implemented** in #2307. §12 lists what the implementation changed.
Date: 2026-12-02.
Issue: none yet.
Background: #1116 and #1372 (the drilled-in screen says the spend band is ALL SESSIONS, and
shows the session's own cost nowhere), #1681 (one row per exchange), #1776 (tool rows),
#865 (column sort), #1047 (subagent blocks), #2292 (`agentop import` is not the inverse of
`agentop export`).

Requirements R1–R26 are numbered so review and the PRs that implement them can cite them. A
requirement says what the system does once built.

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
| UPDATED is exactly the TUI's cell | The report resembles the TUI. An events report's first line names the read time (R18) |
| Tool rows on by default. `--no-tools` turns them off | The TUI shows them. `--no-record` on `agentop exec` is the precedent for a `--no-` flag |
| Output never truncates, has no color, needs no terminal, and reuses the TUI's code | Requirements of the request. §5 says how |

## 3. Commands

```
agentop report sessions [--endpoint URL] [--agent NAME] [--columns LIST] [--sort COLUMN[:asc|:desc]]
                        [--skip-claude-metadata]
agentop report events   [--endpoint URL] --session ID [--columns LIST] [--sort COLUMN[:asc|:desc]]
                        [--no-tools] [--skip-summary] [--skip-claude-metadata]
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
lists only the sessions still in memory. It also reads `GET /v1/pipeline`, as the viewer
does, because the SERVER column follows the router the proxy runs. A failed pipeline read
leaves SERVER out, as it does in the viewer.

**R5.** Titles follow the TUI's rule. The report loads `~/.cortex/session-metadata.json` and
runs the Claude Code title harvest that `agentop observe` runs (`claudeHarvester`), and waits
for it. That costs about 0.7s on a large `~/.claude`. `--skip-claude-metadata` skips the
harvest, as it does for `observe`. Titles the proxy serves still apply.

**R6.** `--agent NAME` lists the sessions of that agent, through the predicate the TUI's agent
scope uses (`sessionListed`). It always narrows the list. The TUI's scope does not when no
session names an agent (`sessionsScope`), so that its list never goes empty; a report asked for
one agent's sessions prints only those. When nothing matches, the body is the TUI's empty-state
sentence ("No session belongs to NAME.").

The TUI's picker hands its scope an agent spelled as the list spells it. A flag is typed, so
the report matches it the way a person means it (`reportAgentScopes`). `other`, in any case,
is Other. Any other name is lowercased and folded the way every read of an agent folds one
(`pipeline.AgentName`). So a retired spelling names the agent it became (`bob-shell` is
`bob`), and a versioned label names its agent. The folded name then matches each agent the
list holds, ignoring case, and those spellings go to `sessionListed`. An unknown name is not
an error: agent names are an open set (an unrecognised client is named by its raw label), so
no list can tell a typo from an agent with no sessions.

**R7.** `report events` reads every event of the session. The first request is
`GET /v1/sessions/{id}?view=summary&limit=2000` (`apiclient.GetSessionPage`). Each later
request adds `&before=<seq>`, where `<seq>` is the lowest Seq among the session's own events
received so far. The TUI loads only the newest 2,000 events and pages older ones on demand. A
report has no demand to wait for.

The report first drops from each page the events at or after the cursor, so a proxy that
ignores the cursor neither loops the report nor repeats a page. Paging stops at the first of
these:

- A page holds an event whose Seq is at or below the latest page's `oldestSeq`, the oldest
  event the session still holds. This is the TUI's test (`oldest <= st.serverOldest`,
  `paging.go`). A view with no `oldestSeq` already starts at that event, so its page is the
  last.
- A page comes back empty, or holds no event older than the cursor.
- A page is newer than the oldest event held. The session restarted while the report read it,
  and its Seq restarted at 1. The check is the TUI's (`applyOlderPage`): the page's last
  event's `At` is after the oldest held event's.
- An event carries Seq 0. The proxy predates Seq, and `before=0` would return the newest page
  again. The TUI refuses to page here ("this proxy is too old to page back").

The first page's `totalEvents` is what the session held when the report started. When the
report stops holding fewer, it prints the events it has, and says on stderr how many events it
left out, or that the session restarted. An event that arrived while it paged is not counted
as left out.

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
`cmd/agentop/cli/cmd_report.go` parses flags and calls it. The column catalog
(`eventColumns`) and the cell formatters are unexported in `tui`. Any other package would
have to copy them, or export dozens of helpers.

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

**R18.** A sessions report is the table alone, with no line above it. An events report's first
line names the session and ends with the local time the report read its data:

- the session's label, `under <parent>` and `not recorded`, as `sessionHeader` assembles
  them, not clipped, and without the viewer's name and version that the TUI's header starts
  with;
- then `SESSION <lifetime cost>`, the sessions pane's COST cell for that session. It is the
  figure #1116 found missing on the drilled-in screen;
- then the time.

`--skip-summary` prints the events table without that line.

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
full id. `--columns LIST` prints the named columns in the order given, any of the eleven,
whatever the pane's conditions say. Names are case-insensitive; `SAVED~` is SAVED, and `CTX`
is CTX(1M), whose parentheses a shell reads as a pattern. An unknown name exits 2 and lists
the valid names. `--columns list` prints each name and what it shows.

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
`report sessions --sort` orders a figure as a number and UPDATED by time, from the figures
the row's cells show (`sessionKeys`), and a text column by its cell. Ties keep the pane's
order. The column need not print.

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
| No IDENTITY banner above the events | It is a summary of the inbound callers, not a row. Each event's detail carries the identity |
| UNITS adds the API-equivalent dollars ("963.2 units (API equivalent $0.15)") | It is that column's full (search) form. R12 prints full forms |
| A pending bucket's SESSION is its id, not its agent | Each row's SESSION is unique and works as `--session` (R12) |
| `--agent` narrows a list in which no session names an agent | The TUI's scope keeps its list from going empty. A report asked for one agent prints that agent's sessions (R6) |
| `--sort` defaults to ascending. The pane's first press sorts descending | A flag has no second press to reverse it. Ascending is what `sort(1)` and SQL's `ORDER BY` default to, and `:desc` asks for the other (R22) |
| No color | Plain text for files and pipes |

## 8. Privacy

A title is derived from prompt text (`docs/session-export.md`, "A title is user content").
Both reports carry text derived from prompts, as the TUI's screens do:

- A sessions report prints every session's title.
- An events report's first line carries the session's title. For a named session, the label
  R18 prints is `<title> (<id>)` (`sessionLabel`). `--skip-summary` leaves the line out.
- An events report's subagent header rows name each subagent by its description, where one
  is known (`subagentLabel`). The description comes from Claude Code's
  `subagents/agent-<id>.meta.json` (`claude.SubagentInfo`): the task that the parent model
  wrote when it started the subagent. A harvest saves it in `~/.cortex/session-metadata.json`
  (`claude.SaveMetadata`). The report reads that file whether or not it harvests, so
  `--skip-claude-metadata` does not leave a saved description out.

The events report's columns print no content. They are the pane's columns, and none of them
shows a prompt or a completion. A tool row's preview, a command and its arguments, is search
text only, and does not print (R13). `cmd/agentop/README.md` and the `report events` help say
all of this.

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
- An 80-rune title (`claude.MaxTitleLen`, the cap every title source applies) and a long
  host print whole.
- The events report's first line prints a long title whole: `sessionHeader`'s clip does not
  apply (R18).
- A subagent header row longer than the first column does not widen it (R15), and a
  subagent's rows print grouped under it (R23).
- A tool row's preview does not print (R13).
- Paging: an `httptest` server holding more than 2,000 events returns all of them, in order,
  with none repeated. A server whose `totalEvents` is lower than the events it pages through
  still returns them all, so a report that stopped on the count fails. A server whose events
  carry Seq 0 gets one request, not a loop (R7).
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
- A flag to print subagent blocks collapsed.

## 11. Files

| File | Change |
|---|---|
| `cmd/agentop/cli/cmd_report.go`, `cmd_report_test.go` | New: flags, endpoint, exit codes |
| `cmd/agentop/tui/report.go`, `report_table.go`, and their tests | New: the headless model and the table writer |
| `cmd/agentop/tui/sessions_pane.go` | R12: the row function moved out |
| `cmd/agentop/tui/search_rows.go` | R12: the whole build of `rowBuilder` |
| `cmd/agentop/tui/events_pane.go` | R13: the row function moved out |
| `cmd/agentop/tui/app.go` | `sessionHeaderParts` (R18) and `mergeHarvest`, moved out so the report shares them. `sessionsEmptySentence`, the pane's empty-state sentence, moved out with them. The report prints that sentence itself, because `--agent` does not go through the viewer's scope (R6) |
| `cmd/agentop/cli/main.go` | Dispatch and the `agentop --help` line |
| `cmd/agentop/README.md`, `docs/using-agentop.md` | The command, and §8's note |

## 12. What the implementation changed

- **The command is in `cmd/agentop/cli`.** agentop's commands moved there when agentop and
  cortex became one binary (#2304), so `cmd_report.go` is `package cli`, and `Main` routes
  `report`.
- **Titles stop at 80 runes.** Every title source caps a title at `claude.MaxTitleLen`, and the
  viewer caps it again (`sessionTitleFor`). No title is longer, so R26 tests that length.
- **The SERVER column needs the pipeline.** R4 reads `/v1/pipeline` too.
- **The row builders.** `rowBuilder` has a whole form (`newWholeRowBuilder`): a cut cell holds
  its full value, and `right` leaves a cell unpadded. `buildSessionsRows(sessionsLayout)` and
  `buildEventsRows(events, eventsLayout)` hold what the two rebuild functions built.
  `toolCellsAligned` is `toolCells` without the alignment, for the report.
- **The read time** reads "as of 2026-12-02 15:04:05 EST".
- **No viewer name, and no sessions line (R18).** The events report's first line drops
  `agentop <version> · `, and the sessions report has no first line. `--skip-summary` drops the
  events line too.
- **Sessions columns and sort (R19, R22).** The pane has no column struct, so the report
  carries a catalog (`sessionsReportColumns`) that a test holds to the pane's headings.
  `buildSessionsRows` takes a `sessionsLayout`: `every` seats AGENT, SERVER and UNITS whatever
  the list holds, and a whole build records each row's figures (`sessionKeys`) for the sort.
  The pane builds neither.
- **Tool cells by column id.** A tool row's cells go by column id, so a `--columns` order that
  puts BYTES, TOKENS, COST or HOST before METHOD keeps the tool's name under METHOD. The
  trailing text follows the last column a tool has a cell for. The pane's catalog order gives
  the same row as before.
- **`--agent` filters the list itself (R6)**, rather than through the viewer's scope. It
  ignores case, accepts `other` for Other, and folds a retired spelling to its agent.
