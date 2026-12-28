package tui

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"

	"github.com/rossoctl/cortex/cmd/agentop/tui/table"
	"github.com/rossoctl/cortex/core/pipeline"
)

// eventColumnID names a column stably, so a selection is keyed by identity rather
// than position: a future column inserted in the middle cannot silently change what
// an existing selection means. (Nothing persists a selection today — it lives in
// m.eventColumns for the process lifetime — so this is the property the naming
// buys, not behaviour already in place.)
type eventColumnID string

const (
	colIndex    eventColumnID = "#"
	colTime     eventColumnID = "TIME"
	colDir      eventColumnID = "DIR"
	colAction   eventColumnID = "ACTION"
	colPlugin   eventColumnID = "PLUGIN"
	colMethod   eventColumnID = "METHOD"
	colStatus   eventColumnID = "STATUS"
	colDuration eventColumnID = "DURATION"
	colTokens   eventColumnID = "TOKENS"
	colCost     eventColumnID = "COST"
	colHost     eventColumnID = "HOST"
	colBytes    eventColumnID = "BYTES"
)

// cellContext is what a cell function needs beyond the event itself.
//
// Passing one struct keeps every cell function the same shape, rather than some taking an
// event and others taking five arguments.
type cellContext struct {
	m   *model
	row eventRow
	// ids pairs a request event with its response, computed once per rebuild by
	// computeEventPairs. Carried here rather than recomputed per cell.
	ids map[*pipeline.SessionEvent]int
	// blockIDs renumbers a subagent block's member exchanges from 1 (#1047): the
	// block reads as the subagent's own transcript, so its first exchange is 1,
	// not the session-wide number the main conversation's rows keep. Nil unless
	// blocks were collected this rebuild; a lookup that misses falls through to
	// ids, which is what a main row always takes.
	blockIDs map[*pipeline.SessionEvent]int
	// invs is this row's invocations, computed once in the row loop.
	//
	// rebuildEventsTable already needs them for the quiet check, and
	// rowAction returns ACTION and PLUGIN together — so having each of those two
	// cells call row.invocations() ran it three times per row and discarded half of
	// rowAction's result twice. invocations() allocates (allInvocations, plus an
	// append when a tunnel row is folded in) and eventAction walks the slice twice,
	// on up to 500 rows for every SSE event and every resize.
	//
	// Carrying it also makes it structural rather than incidental that the ACTION
	// and PLUGIN cells agree: they now read one rowAction result instead of two.
	invs []pipeline.Invocation
	// action and plugin are that one rowAction result.
	action string
	plugin string
	// lost is rowLost's answer for this row, decided once per rebuild against one instant.
	lost bool
	// width is the declared width of the column being filled, set per column in
	// the row loop.
	//
	// PLUGIN and HOST previously hardcoded 18 and 20 in their truncation calls,
	// duplicating the width two lines above them — the same drift actionColWidth and
	// methodColWidth were named to prevent, in the one file whose premise is that a
	// column is a single definition. Reading it from here means changing a width
	// cannot leave a truncation behind.
	width int
}

// eventColumn is one column: how to head it, how wide, and how to fill it.
//
// Header and cell live together on purpose. They were two parallel slices —
// []table.Column and a positional table.Row literal — maintained by hand, so
// inserting a column meant editing both in step and a mismatch silently shifted
// every cell right of it into the wrong heading.
type eventColumn struct {
	id    eventColumnID
	width int
	// cell renders this column for one row.
	//
	// Returns the VALUE, unpadded: alignment is rightAlign's business, applied by
	// render below, so a cell function cannot align itself in a way its header does
	// not know about. That is what went wrong — see rightAlign.
	cell func(cellContext) string
	// full is the cell with unlimited room, for a column whose cell cuts itself to the
	// column (PLUGIN, METHOD, HOST); nil where the cell is already whole. Search reads it.
	full func(cellContext) string
	// rightAlign presses this column's values, and its heading, against the column's
	// right edge. For the numeric columns: figures are compared down a column, which
	// needs their last digits in one place.
	//
	// ONE FLAG FOR BOTH, which is the point. The three numeric cells each called
	// padLeft themselves and nothing did the same for the header, so bubbles rendered
	// every heading left-flush and TOKENS sat eleven columns from the figure it
	// named. Declaring the alignment on the column means the header cannot be left
	// out of it: render and tableColumns read this same field.
	rightAlign bool
	// fitsContent makes width a cap rather than the width: the column renders as wide
	// as its widest cell in the session, and never narrower than its heading with a
	// sort glyph. See measureColumns.
	//
	// For columns whose widest cell is rare. TOKENS and COST are sized for a tool-prune
	// saving appended to the figure, which most pipelines never produce — and because
	// they right-align, every column reserved for it was blank space to the left of
	// every figure (#1208).
	//
	// Such a cell must not read cc.width. It is evaluated once per row, before the width
	// is known, and the row shows that string rather than evaluating it again.
	// TestFitsContentCellsIgnoreWidth holds every fitsContent column to it.
	fitsContent bool
	// defaultOn is whether the column shows without the user asking.
	defaultOn bool
	// desc is the one-line explanation shown beside the name in the picker. Twelve
	// abbreviated headers are not self-describing — DIR and METHOD least of all —
	// and a picker that only lists names asks the user to guess.
	desc string
	// keep ranks a column against being dropped when the terminal is too narrow.
	// Higher survives longer.
	//
	// Separate from defaultOn because the two are different questions: HOST is now
	// shown by default AND must outlive the columns it competes with, since it is
	// the one the user came for (#866). Ranking by defaultOn alone made every
	// default equally expendable and HOST — last in display order — the first to go.
	keep int
	// sortKey extracts the value this column orders by (#865). nil means the column
	// cannot be sorted on — only "#", whose order IS the chronological order the
	// exchange numbers are assigned in, so sorting by it is what sorting by nothing
	// already does.
	//
	// Deliberately NOT the rendered cell string. durationCell emits "340ms" and
	// "1.20s", which compare lexically as 340ms > 1.20s — backwards, and on exactly
	// the column issue #865 names. TOKENS ("70.6k(−3.1k)→9") and COST
	// ("$0.2546(−$0.0037)") carry a "k" suffix, a currency sigil and a parenthesised
	// second figure, none of which sort either.
	//
	// Takes a cellContext rather than an event because a row is an exchange (#1681), and
	// the figures of most columns are on its response. Sharing the input means the key
	// and the cell cannot disagree about which response a row belongs to.
	sortKey func(cellContext) sortValue
}

// rowKey is one rendered row's sort position: the column's value, plus which
// exchange the row belongs to.
//
// exchange is an ARRIVAL index — a position in the session's full row list. Each row is one exchange (#1681), so exchange is the row's own
// arrival index. A tool row has the index of its exchange. It is only ever compared, never
// used to index a slice, so it stays meaningful next to a filtered `keys`.
type rowKey struct {
	val      sortValue
	exchange int
}

// sortValue is one row's position along one column.
//
// Two fields rather than a single float64: HOST, PLUGIN and METHOD have no numeric
// reading, and mapping strings onto floats to force one would either collide or
// need a full collation table. Two rather than an interface{}, because every
// comparison is between two cells of the SAME column, so exactly one of the fields
// is ever live and a type switch per comparison buys nothing.
//
// The zero value sorts first ascending / last descending, which is where a blank
// cell belongs: "no figure published" is not "zero dollars", and a descending sort
// by COST should open with the most expensive call rather than with every row the
// proxy could not price.
type sortValue struct {
	// numeric selects which field decides. Set per column, never per row, so a
	// column cannot compare a number against a string.
	numeric bool
	num     float64
	str     string
}

// less orders two cells of one column. Ascending; the caller flips for descending.
func (a sortValue) less(b sortValue) bool {
	if a.numeric {
		return a.num < b.num
	}
	return a.str < b.str
}

// numKey and strKey keep the eventColumns table readable — a column declares what
// it sorts on, not how sortValue is shaped.
func numKey[T int | int64 | float64 | time.Duration](n T) sortValue {
	return sortValue{numeric: true, num: float64(n)}
}

func strKey(s string) sortValue { return sortValue{str: s} }

// durationSortKey ranks a tunnel row with the blank ones: its DURATION is how long the
// tunnel stayed open, not how long a call took.
func durationSortKey(c cellContext) sortValue {
	if a := answer(c.row); !a.Tunnel {
		return numKey(a.Duration)
	}
	return numKey(0)
}

// Keep ranks. Only the ordering matters, not the values.
const (
	keepLow    = 0 // give these up first
	keepNormal = 1
	keepHigh   = 2 // give these up last
)

// eventColumns is the single definition every events-table column comes from, in
// display order.
var eventColumns = []eventColumn{
	{id: colIndex, width: 4, defaultOn: true, keep: keepHigh,
		desc: "exchange number: one per request and its response, numbered per subagent block",
		cell: func(c cellContext) string {
			if id, ok := c.blockIDs[c.row.event]; ok {
				return strconv.Itoa(id)
			}
			if id, ok := c.ids[c.row.event]; ok {
				return strconv.Itoa(id)
			}
			return ""
		}},
	// 11 is that format's width, which every value has.
	//
	// UnixNano, not the rendered "15:04:05.00": that string drops the date and
	// truncates to hundredths, so it collates two events a day apart as equal and
	// sorts 23:59 above 00:01 from the following morning.
	{id: colTime, width: 11, defaultOn: true, keep: keepNormal,
		desc:    "wall-clock time the request was recorded",
		cell:    func(c cellContext) string { return c.row.event.At.Format("15:04:05.00") },
		sortKey: func(c cellContext) sortValue { return numKey(c.row.event.At.UnixNano()) }},
	{id: colDir, width: 4, defaultOn: true, keep: keepLow,
		desc: "in = toward your agent, out = toward an upstream; │ marks a subagent's row",
		// "│" prefixes a subagent's row while its block is expanded (#1047) — the
		// indent that says which rows are inside the block. It lives in THIS column
		// because it is the first with a spare character ("out" is three of four),
		// so the gutter costs no width and no refit. Only while blocks are active:
		// under a sort the rows render flat (see rebuildEventsTable), and the
		// subagent id still names the row in the detail pane. A search for "out"
		// still matches, the gutter being a prefix.
		cell: func(c cellContext) string {
			d := shortDirection(c.row.event.Direction)
			if c.row.event.Subagent != "" && c.m.subagentBlocks != nil {
				return "│" + d
			}
			return d
		},
		// The bare direction, not the guttered cell: a sort groups like with like,
		// and the gutter is not a value.
		sortKey: func(c cellContext) sortValue { return strKey(shortDirection(c.row.event.Direction)) }},
	// c.action, the value the cell shows — not actionRank. The rank orders by
	// severity for topInvocation's "which invocation headlines this row" question;
	// a user sorting the ACTION column is grouping like with like, and a severity
	// order would put rows under a heading whose alphabet they do not follow.
	{id: colAction, width: actionColWidth, defaultOn: true, keep: keepNormal,
		desc:    "what took effect: deny, modify, observe, allow, or tunnel",
		cell:    func(c cellContext) string { return c.action },
		sortKey: func(c cellContext) sortValue { return strKey(c.action) }},
	// Sorts on the FULL plugin name, not the truncated cell: two plugins sharing an
	// 18-character prefix render identically and would otherwise tie arbitrarily.
	{id: colPlugin, width: 18, defaultOn: true, keep: keepNormal,
		desc: "which plugin acted; blank when none did",
		cell: proxyOnly(func(c cellContext) string {
			p := c.plugin
			return trunc(p, c.width)
		}),
		full:    proxyOnly(func(c cellContext) string { return c.plugin }),
		sortKey: func(c cellContext) sortValue { return strKey(c.plugin) }},
	// methodColWidth rather than 22: the widest realistic value is a model name
	// ("claude-opus-5"), and the columns freed pay for splitting TOKENS and COST
	// apart below.
	{id: colMethod, width: methodColWidth, defaultOn: true, keep: keepNormal,
		desc: "protocol operation: model name, MCP or A2A method",
		cell: func(c cellContext) string { return eventMethod(*c.row.event) },
		full: func(c cellContext) string { return eventMethodValue(*c.row.event) },
		// eventMethodValue, not eventMethod: the latter is the former truncated to
		// methodColWidth, and two long model names sharing a prefix must not tie.
		sortKey: func(c cellContext) sortValue { return strKey(eventMethodValue(*c.row.event)) }},
	// The integer, not statusCell's string: the cell can carry an error marker, and
	// a numeric sort is what puts the 5xx rows together at one end.
	//
	// Right-aligned like the figures after it. Left-aligned, the spare room of its
	// own 7 columns and of DURATION's 9 met between a status and its duration, which
	// put the widest gap in the row between two values of the same exchange.
	{id: colStatus, width: 7, defaultOn: true, keep: keepNormal, rightAlign: true,
		desc: "HTTP status of the response: blank while on its way, lost when none came",
		cell: proxyOnly(func(c cellContext) string {
			if c.lost {
				return "lost"
			}
			return statusCell(*answer(c.row))
		}),
		sortKey: func(c cellContext) sortValue { return numKey(answer(c.row).StatusCode) }},
	// The Duration itself. This is the column #865 is about ("the events with the
	// longest duration"), and the one where sorting the rendered string is most
	// obviously wrong: "340ms" > "1.20s" lexically.
	//
	// 9 is the heading with a sort glyph, which is wider than anything durationCell
	// produces ("12.34s", "59m59s").
	{id: colDuration, width: 9, defaultOn: true, keep: keepLow, rightAlign: true,
		desc:    "how long the exchange took; for a tool: from the reply to the next request of the same agent",
		cell:    proxyOnly(func(c cellContext) string { return durationCell(*answer(c.row)) }),
		sortKey: durationSortKey},
	// On by default since #1309. It was off because only an opaque tunnel's close row had
	// a figure, so the column cost every terminal 17 columns of mostly blank — and an
	// operator asking how big the request that overran a model's context window was found
	// it blank on every row and resorted to measuring the yanked event's JSON, which is
	// not the body. Ordinary request and response rows now carry a figure, so the reason
	// for opt-in is gone.
	//
	// 17 is both directions at their widest ("↑999.9GB ↓999.9GB"). A merged row shows the
	// request's ↑ and the response's ↓ (#1681), so this is now the width of an ordinary
	// row too. keepLow stays — it is still the first column a narrow terminal drops. The
	// total is the sort key, so a descending sort finds the biggest exchange.
	{id: colBytes, width: 17, defaultOn: true, keep: keepLow, rightAlign: true,
		desc: "body bytes: ↑ request sent, ↓ response received",
		cell: proxyOnly(func(c cellContext) string {
			e := *answer(c.row)
			e.BytesUp, e.BytesDown = exchangeBytes(c.row)
			return bytesCell(e)
		}),
		sortKey: func(c cellContext) sortValue {
			up, down := exchangeBytes(c.row)
			return numKey(up + down)
		}},
	// 20: the widest merged cell measured on real traffic, "100.0k(−10.3k)→99.9k" (#1681).
	// A cap, not the width: fitsContent renders the column as wide as the session's widest
	// cell, and without a saving most cells are "70.6k→9".
	{id: colTokens, width: 20, defaultOn: true, keep: keepLow, rightAlign: true, fitsContent: true,
		desc:    "prompt→output tokens, and what the context operators saved",
		cell:    func(c cellContext) string { return exchangeTokensCell(c.row) },
		sortKey: func(c cellContext) sortValue { return numKey(rowTokens(c)) }},
	// 19 fits the widest cell the formatter can produce: "<$0.0001(−<$0.0001)",
	// where both halves fell under the four-decimal floor. The ordinary shape is
	// "$0.2546(−$0.0037)" at 17.
	//
	// A cap, like TOKENS': without a saving the ordinary cell is "$0.2546", at 7.
	{id: colCost, width: 19, defaultOn: true, keep: keepLow, rightAlign: true, fitsContent: true,
		desc:    "the exchange's estimated cost, and what the context operators saved",
		cell:    func(c cellContext) string { return exchangeCostCell(c.row) },
		sortKey: func(c cellContext) sortValue { return numKey(rowCostUSD(c)) }},
	// keepHigh: the column #866 was filed about. Last in display order, so without
	// a rank it is the first thing a narrow terminal drops — which is how it came
	// to be declared but never visible.
	{id: colHost, width: 20, defaultOn: true, keep: keepHigh,
		desc: "host the message was sent to",
		cell: proxyOnly(func(c cellContext) string { return trunc(c.row.event.Host, c.width) }),
		full: proxyOnly(func(c cellContext) string { return c.row.event.Host }),
		// hostOnly, so "api.example.com:443" and "api.example.com" sort together
		// rather than the port deciding. Full host, not the truncated cell, for the
		// same reason PLUGIN uses the full name.
		sortKey: func(c cellContext) sortValue { return strKey(hostOnly(c.row.event.Host)) }},
}

// proxyOnly makes f give "n/a" on an imported exchange: only the proxy measures that column,
// and a blank would read as a live value of zero.
func proxyOnly(f func(cellContext) string) func(cellContext) string {
	return func(c cellContext) string {
		if c.row.event.Imported() {
			return importedNA
		}
		return f(c)
	}
}

// importedNA is the cell of a column that an imported exchange has no value for.
const importedNA = "n/a"

// render is one cell as the table receives it: the column's value, aligned the way the column
// declares.
//
// Sets cc.width itself rather than trusting the caller to, so the width a cell truncates
// against and the width it is aligned into are read from the same place — the column. The copy
// is local (cellContext is passed by value), so nothing leaks into the next column's turn.
//
// The header counterpart is tableColumns, which reads the same rightAlign field.
func (c eventColumn) render(cc cellContext) string {
	cc.width = c.width
	return c.align(c.cell(cc))
}

// align is the alignment half of render, for a value already evaluated — a measured
// column's cell, which measureColumns produced and the row loop does not evaluate again.
func (c eventColumn) align(v string) string {
	if c.rightAlign {
		return padLeft(v, c.width)
	}
	return v
}

// rowTokens and rowCostUSD are the numeric readings behind the TOKENS and COST cells, for
// sorting (#865) and for a subagent block's rollup: the exchange's totals (#1681). Zero means
// "nothing to order by" — no figure published, or no response yet — and lands at the bottom
// of a descending sort.
func rowTokens(c cellContext) int {
	resp := exchangeResp(c.row)
	if resp == nil || resp.Inference == nil {
		return 0
	}
	return pipeline.PromptTokensOf(resp.Inference) + outputTokens(resp.Inference)
}

func rowCostUSD(c cellContext) float64 {
	resp := exchangeResp(c.row)
	if resp == nil {
		return 0
	}
	usd, _ := exchangeCost(resp)
	return usd
}

// defaultColumnSelection is the set shown before the user chooses.
func defaultColumnSelection() map[eventColumnID]bool {
	out := make(map[eventColumnID]bool, len(eventColumns))
	for _, c := range eventColumns {
		out[c.id] = c.defaultOn
	}
	return out
}

// selectedColumns returns the visible columns in display order.
//
// Falls back to the defaults on an empty selection rather than rendering a table
// with no columns: a user who turns everything off should get a chart back, not a
// blank pane they cannot recover from without restarting.
func selectedColumns(sel map[eventColumnID]bool) []eventColumn {
	var out []eventColumn
	for _, c := range eventColumns {
		if sel[c.id] {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		for _, c := range eventColumns {
			if c.defaultOn {
				out = append(out, c)
			}
		}
	}
	return out
}

// sortGlyphAsc and sortGlyphDesc mark the sorted column in its own header.
//
// One column wide each, which is what makes the marker free: measured against
// bubbles v1.0.0, headersView renders
// runewidth.Truncate(col.Title, col.Width, "…"), and Truncate leaves a string
// whose width EQUALS the limit alone. Every header plus one glyph fits its
// declared width, with DIR (4 of 4), STATUS (7 of 7) and
// DURATION (9 of 9) exactly on the boundary — so no column had to be widened and
// fitColumns' arithmetic is untouched. TestTableColumns_SortGlyphFitsEveryWidth
// pins that, since a longer header or a tighter width would silently start
// clipping the column's NAME. A fitsContent column can render narrower than its
// declared width, so measureColumns floors it at the same header plus glyph.
const (
	sortGlyphAsc  = "▲"
	sortGlyphDesc = "▼"
)

// tableColumns converts the selection into the bubbles column slice, marking the
// sorted column (#865) and right-aligning the heading of every column that
// right-aligns its cells — the header half of eventColumn.rightAlign.
//
// The glyph goes on BEFORE the padding, so the marker stays against the name's right edge
// where a reader expects it rather than drifting to the column's far side. It costs one of the
// column's own columns either way, which is what TestTableColumns_SortGlyphFitsEveryWidth
// measures.
//
// sortCol is "" for chronological order, in which case no header carries a glyph —
// which is what newEventsTable passes, having no sort state to consult.
func tableColumns(cols []eventColumn, sortCol eventColumnID, desc bool) []table.Column {
	out := make([]table.Column, 0, len(cols))
	for _, c := range cols {
		title := string(c.id)
		if sortCol != "" && c.id == sortCol {
			if desc {
				title += sortGlyphDesc
			} else {
				title += sortGlyphAsc
			}
		}
		if c.rightAlign {
			title = rightAlignHeader(title, c.width)
		}
		out = append(out, table.Column{Title: title, Width: c.width})
	}
	return out
}

// eventRowKind is what an events table row shows, by row index: the hook cannot tell a tool
// row or a block header from its cells, because hidden columns change them.
type eventRowKind uint8

const (
	eventRowExchange eventRowKind = iota
	eventRowTool
	eventRowHeader
	// eventRowQuiet is an exchange row no plugin acted on: background traffic.
	eventRowQuiet
	// eventRowToolKey is a tool row whose DURATION is its exchange's sort key: bold DURATION.
	eventRowToolKey
	// eventRowDay is a day separator (events_days.go).
	eventRowDay
)

// eventCellStyle is the events table's cell style hook for the columns cols, in the order
// tableColumns hands them to the table, the rows of kinds, and the table's rows. It reads each
// cell's column by id, never by position or header, so a hidden or sorted column moves no ink
// to another column.
func eventCellStyle(cols []eventColumn, kinds []eventRowKind, rows []table.Row) table.CellStyleFunc {
	ids := make([]eventColumnID, len(cols))
	for i, c := range cols {
		ids[i] = c.id
	}
	return dashDim(func(r int, row table.Row, col int) lipgloss.Style {
		kind := eventRowExchange
		if r < len(kinds) {
			kind = kinds[r]
		}
		switch kind {
		case eventRowHeader:
			return styleAccent
		case eventRowDay:
			return styleMutedBold
		}
		v := strings.TrimSpace(row[col])
		// A one-cell row spans the table: the older-events row.
		if len(row) == 1 && len(ids) > 1 {
			return styleNone
		}
		// An empty cell has no text to ink, and an ink on it only adds escape bytes.
		if col >= len(ids) || v == "" {
			return styleNone
		}
		// A tool row steps back: all muted, except live state (running, ⋯) and a failed tool.
		if kind == eventRowTool || kind == eventRowToolKey {
			switch ids[col] {
			case colDuration:
				running := strings.HasPrefix(v, "⋯")
				switch {
				case kind == eventRowToolKey && running:
					return styleWarn.Bold(true)
				case kind == eventRowToolKey:
					return styleAccentBold
				case running:
					return styleWarn
				}
			case colStatus:
				if g := statusGroup(v); g == groupWarn || g == groupError {
					return groupStyle(g)
				}
			}
			return styleMuted
		}
		// A quiet row steps back: all muted, except a failed STATUS. In a run of quiet rows,
		// a DIR, ACTION, PLUGIN, METHOD or HOST that repeats the row above is dim, so the run
		// reads as one block.
		if kind == eventRowQuiet {
			switch ids[col] {
			case colStatus:
				if statusGroup(v) == groupError {
					return styleError
				}
			case colDir, colAction, colPlugin, colMethod, colHost:
				if r > 0 && r <= len(rows) && kinds[r-1] == eventRowQuiet &&
					col < len(rows[r-1]) && strings.TrimSpace(rows[r-1][col]) == v {
					return styleDim
				}
			}
			return styleMuted
		}
		switch ids[col] {
		case colIndex, colTime, colHost, colBytes:
			return styleMuted
		case colDir:
			switch strings.TrimPrefix(v, "│") {
			case "out":
				return styleOutbound
			case "in":
				return styleInbound
			}
		case colAction:
			return groupStyle(actionGroup(v))
		case colStatus:
			return groupStyle(statusGroup(v))
		}
		return styleNone
	})
}

// measureColumns evaluates each fitsContent column in cols for every row in ctxs. It returns
// the width each needs — its widest cell, no narrower than its heading with a sort glyph and
// no wider than its declared width — and the cells themselves, indexed like ctxs.
//
// The cells are returned so the row loop shows them rather than evaluating them again. TOKENS
// and COST each decode the cost record, and evaluating them twice made a rebuild of a
// 2,000-event session 1.76x slower (BenchmarkRebuildEventsTable) — paid on every SSE event.
// That reuse is why a fitsContent cell must not read cc.width: it is evaluated here, before
// the width is known.
//
// The floor includes the glyph whether or not the column is sorted, so sorting a column
// cannot widen it — the same reason every declared width leaves room for one (see
// sortGlyphAsc).
//
// ctxs should be every row of the session, not only the rendered ones. Measured over the
// rendered rows, collapsing the one row with a saving would narrow TOKENS until it was
// shown again.
func measureColumns(cols []eventColumn, ctxs []cellContext) (widths map[eventColumnID]int,
	cells map[eventColumnID][]string) {
	widths = make(map[eventColumnID]int)
	cells = make(map[eventColumnID][]string)
	for _, c := range cols {
		if !c.fitsContent {
			continue
		}
		w := max(lipgloss.Width(string(c.id)+sortGlyphAsc), lipgloss.Width(string(c.id)+sortGlyphDesc))
		vs := make([]string, len(ctxs))
		for i, cc := range ctxs {
			vs[i] = c.cell(cc)
			w = max(w, lipgloss.Width(vs[i]))
		}
		widths[c.id] = min(w, c.width)
		cells[c.id] = vs
	}
	return widths, cells
}

// sizedColumns returns cols with each fitsContent column at the width measureColumns
// measured for it. A column widths has no entry for keeps its declared width — the cap, so
// an unmeasured column is over-reserved rather than clipped.
func sizedColumns(cols []eventColumn, widths map[eventColumnID]int) []eventColumn {
	out := slices.Clone(cols)
	for i, c := range out {
		if w, ok := widths[c.id]; ok && c.fitsContent {
			out[i].width = w
		}
	}
	return out
}

// layoutColumns is the events table's columns as they render: the selection, with each
// fitsContent column sized to the session, fitted to the terminal.
//
// One function because three places need this answer and must agree on it: the table,
// the picker's "(no room)" marker, and the tests that read cells by column. A picker
// fitting declared widths would mark COST as having no room on a terminal where the table
// is showing it.
func layoutColumns(sel map[eventColumnID]bool, widths map[eventColumnID]int,
	termWidth int) (fitted []eventColumn, dropped int) {
	return fitColumns(sizedColumns(selectedColumns(sel), widths), termWidth)
}

// whole is c's cell with unlimited room.
func (c eventColumn) whole(cc cellContext) string {
	if c.full != nil {
		return c.full(cc)
	}
	return c.cell(cc)
}

// droppedColumns is the selected columns the terminal had no room for: in selected and not
// in shown.
func droppedColumns(selected, shown []eventColumn) []eventColumn {
	var out []eventColumn
	for _, c := range selected {
		if !slices.ContainsFunc(shown, func(s eventColumn) bool { return s.id == c.id }) {
			out = append(out, c)
		}
	}
	return out
}

// eventSearchRow is one row's full text: each shown column that cuts its cell, in full, and
// each dropped column's whole cell.
func eventSearchRow(shown, dropped []eventColumn, cc cellContext) table.SearchRow {
	sr := table.SearchRow{Cells: make([]string, len(shown))}
	for i, c := range shown {
		if c.full != nil {
			sr.Cells[i] = c.full(cc)
		}
	}
	for _, c := range dropped {
		sr.Dropped = append(sr.Dropped, c.whole(cc))
	}
	return sr
}

// cellPadding is what bubbles adds to every cell's declared width.
//
// TWO, not one: bubbles pads each cell on BOTH sides rather than putting a single
// space between them. table.DefaultStyles sets Cell and Header to
// `Padding(0, 1)`, renderRow runs each value through styles.Cell.Render and
// headersView through styles.Header.Render, and this repo's tableStyles() keeps
// both paddings (it only adds Foreground/Bold). So a column occupies width+2 and
// a row is sum(width) + 2n.
//
// Modelling it as +1 made fitColumns systematically under-count, so the fitting
// the whole feature rests on never actually fit — measured against bubbles v1.0.0,
// a row of all twelve columns renders at 168 while columnsWidth reported 156. At
// 80 the table overflowed by one column and wrapped, costing two terminal rows per
// event and throwing off the SetHeight accounting; between 156 and 167 it was
// worse, because dropped==0 meant the footer said nothing and the picker showed no
// "(no room)" while 8-12 columns sat off the edge — issue #866's exact failure
// mode at a different width.
const cellPadding = 2

// borderWidth is what styleBorder costs: one column each side. It has no padding —
// Border(RoundedBorder()).BorderForeground(colorMuted) — so the panel is its
// content plus two, and reserving four trimmed the hint line two columns earlier
// than necessary.
const borderWidth = 2

// columnsWidth is how many terminal columns a selection needs: each column's
// declared width plus the cellPadding bubbles adds around it.
func columnsWidth(cols []eventColumn) int {
	w := 0
	for _, c := range cols {
		w += c.width + cellPadding
	}
	return w
}

// fitColumns keeps as many selected columns as the terminal holds, and reports how
// many it had to drop.
//
// Explicit rather than letting bubbles clip: at their declared widths the default
// columns need 166 terminal columns (142 of width plus two of bubbles padding per
// column, see columnsWidth), so HOST simply was not there and nothing said so. The
// count feeds the footer, which is what issue #866 asks for.
//
// Drops from the right by the static keep rank, so the columns that identify a row
// outlive the ones that merely annotate it.
//
// Never returns an empty slice: one clipped column beats a blank pane.
func fitColumns(cols []eventColumn, width int) (fitted []eventColumn, dropped int) {
	if width <= 0 || columnsWidth(cols) <= width {
		return cols, 0
	}

	// Give up low-ranked columns first, then normal, then high — and within a rank,
	// from the right. Ranking by "is it a default" instead made every default
	// equally expendable, so HOST (last in display order) went first, which is the
	// failure #866 describes.
	//
	// Index 0 is never sacrificed: "#" pairs a request with its response, and
	// without it the timeline cannot be read at all.
	sacrificeOrder := make([]int, 0, len(cols))
	for _, rank := range []int{keepLow, keepNormal, keepHigh} {
		for i := len(cols) - 1; i > 0; i-- {
			if cols[i].keep == rank {
				sacrificeOrder = append(sacrificeOrder, i)
			}
		}
	}

	drop := make(map[int]bool, len(cols))
	used := columnsWidth(cols)
	for _, i := range sacrificeOrder {
		if used <= width {
			break
		}
		drop[i] = true
		// cellPadding, matching what columnsWidth charged. Crediting back +1 against
		// a +2 charge refunded one column too little per drop.
		used -= cols[i].width + cellPadding
	}

	// Second pass: take back what still fits.
	//
	// The loop above is greedy and never reconsiders, so it overshoots whenever the
	// column that finally gets it under the limit is a wide one. At 80 it stood at 81
	// — one column over — and had to give up an 18-wide PLUGIN to comply, landing at
	// 61 and leaving 19 columns unused while DIR (6), STATUS (9), DURATION (12) and
	// TOKENS (19) each would have fit in that slack.
	//
	// Restoring in REVERSE sacrifice order returns the most valuable candidates
	// first: the last thing given up was the least expendable, so it has the best
	// claim on the room that turned out to be there. A column that does not fit is
	// skipped rather than ending the pass, since a narrower one further back may
	// still fit — which is exactly the COST-then-TOKENS case at 80.
	for i := len(sacrificeOrder) - 1; i >= 0; i-- {
		idx := sacrificeOrder[i]
		if !drop[idx] {
			continue
		}
		cost := cols[idx].width + cellPadding
		if used+cost <= width {
			delete(drop, idx)
			used += cost
		}
	}

	for i, c := range cols {
		if !drop[i] {
			fitted = append(fitted, c)
		}
	}
	return fitted, len(drop)
}

// renderColumnPicker draws the column selector as a centred popup.
//
// A popup rather than the footer line this replaced: twelve abbreviated headers
// are not self-describing, and a one-line list had no room to say what DIR or
// METHOD mean. A box gives every column its own row, a checkbox, and a
// description — which is the difference between choosing and guessing.
//
// A column that is selected but will not fit the current terminal is marked, so
// enabling something and seeing no change is explained in place rather than only
// by the footer's count.
//
// widths is what the table measured for its fitsContent columns (model.eventColWidths), so
// the marker is judged against the widths the table is actually using.
func renderColumnPicker(sel map[eventColumnID]bool, widths map[eventColumnID]int,
	cursor, width, height int, sortCol eventColumnID, sortDesc bool) string {
	fitted, _ := layoutColumns(sel, widths, width)
	visible := make(map[eventColumnID]bool, len(fitted))
	for _, c := range fitted {
		visible[c.id] = true
	}

	var b strings.Builder
	b.WriteString(renderTitle("COLUMNS"))
	b.WriteString("\n\n")

	// Bound the list to what the terminal can actually show.
	//
	// overlayCenter breaks out at `row >= len(out)`, so rows past the bottom edge
	// are dropped silently — and the LAST row is the key hints, the one thing a
	// stuck user needs. Verified: at 12 lines the "[esc] close" hint disappeared
	// entirely. The `height` parameter was accepted and ignored; this is the guard
	// it exists for.
	//
	// Reserve, counted against the rendered panel rather than guessed: 2 border
	// rows + title + blank after it + blank before the hint + hint = 6, plus 1 for
	// the "N of M shown" note that appears exactly when the list is clipped.
	rows := len(eventColumns)
	if height > 0 {
		if avail := height - 7; avail < rows {
			rows = avail
		}
		// Always show at least one column row, however short the terminal: a picker
		// with a title and no columns is worse than one that is obviously clipped.
		// Below ~8 lines the panel cannot fit its own border, title and hint, so it
		// is clipped by overlayCenter — a physical limit of a bordered modal, not
		// something this guard can recover. At 8 it degrades correctly: fitHintLine
		// drops "[↑↓] move" and keeps close/quit.
		if rows < 1 {
			rows = 1
		}
	}
	// Scroll the window so the cursor stays visible, rather than clipping the tail
	// and leaving the selection off-screen where space toggles something unseen.
	start := 0
	if cursor >= rows {
		start = cursor - rows + 1
	}
	end := start + rows
	if end > len(eventColumns) {
		end = len(eventColumns)
		if start = end - rows; start < 0 {
			start = 0
		}
	}

	for i, c := range eventColumns {
		if i < start || i >= end {
			continue
		}
		box := "[ ]"
		if sel[c.id] {
			box = "[x]"
		}
		// The sorted column is marked here as well as in the table header, because
		// this popup is where the sort is CHOSEN: `s` cycles three states and an
		// operator pressing it needs to see which one they landed in without closing
		// the modal to look at the table behind it.
		name := string(c.id)
		if sortCol != "" && c.id == sortCol {
			if sortDesc {
				name += sortGlyphDesc
			} else {
				name += sortGlyphAsc
			}
		}
		name = fmt.Sprintf("%-10s", name)

		// Mark a selection the terminal cannot honour. Without this, turning HOST
		// on in an 80-column window looks like the checkbox did nothing.
		//
		// BEFORE the description, not after: the MaxWidth backstop truncates from the
		// right, so a marker appended to a long row was the first thing cut — ACTION's
		// row at 60 columns rendered as "… observe, allow, or" with the marker gone
		// entirely, losing the signal and keeping the prose that merely qualifies it.
		// This way a narrow terminal loses the explanation instead.
		marker := ""
		if sel[c.id] && !visible[c.id] {
			marker = styleMuted.Render("(no room) ")
		}
		line := fmt.Sprintf("%s %s %s%s", box, name, marker, c.desc)

		if i == cursor {
			b.WriteString(styleTitle.Render("▸ " + line))
		} else {
			b.WriteString("  " + line)
		}
		b.WriteString("\n")
	}

	if end-start < len(eventColumns) {
		b.WriteString(styleMuted.Render(fmt.Sprintf("  … %d of %d shown (terminal too short)",
			end-start, len(eventColumns))))
		b.WriteString("\n")
	}

	b.WriteString("\n")
	// fitHintLine, so a narrow terminal drops hints from the front and keeps
	// [q] quit rather than wrapping the line. Same treatment the footer gets.
	b.WriteString(renderHints(fitHintLine(
		"[↑↓] move  [space] toggle  [s] sort  [r] reset  [esc]/[enter] close  [q] quit",
		width-borderWidth)))

	// MaxWidth as a backstop. overlayCenter is explicit that bounding the panel is
	// the caller's job — it renders an over-wide panel flush-left and lets the
	// content spill — and renderHelpOverlay holds up its end the same way.
	box := styleBorder
	if width > 0 {
		box = box.MaxWidth(width)
	}
	return box.Render(b.String())
}

// anyColumnSelected reports whether the user has at least one column on.
//
// Distinct from len(selectedColumns(sel)) > 0, which is never zero: that function
// substitutes the defaults for an empty selection, so it cannot answer "did the
// user turn everything off". The toggle handler needs exactly that question.
func anyColumnSelected(sel map[eventColumnID]bool) bool {
	for _, c := range eventColumns {
		if sel[c.id] {
			return true
		}
	}
	return false
}

// toolHasCell reports whether a tool row has a cell of its own under column id: the columns up to
// DURATION, ACTION's blank included. A tool has no bytes, tokens, cost or host of its own.
func toolHasCell(id eventColumnID) bool {
	switch id {
	case colIndex, colTime, colDir, colAction, colPlugin, colMethod, colStatus, colDuration:
		return true
	}
	return false
}

// toolCells is the cells of tool row tr (#1776), whose exchange is cc. The columns up to
// DURATION get the tool's own cells. At the first shown column after them, one last cell
// holds the trailing text, and the table spans it to the right edge. sr is the row's search
// row: text that no shown column holds goes in Dropped, so a search still finds it. The
// preview is never shown, so it is always in Dropped.
func toolCells(cols []eventColumn, cc cellContext, tr eventRow, now time.Time) (table.Row, table.SearchRow) {
	return toolCellsAligned(cols, cc, tr, now, true)
}

// toolCellsAligned is toolCells, with each cell aligned the way its column declares when align is
// set. A report aligns its own columns, so its cells are not.
//
// The cells go by column id, not position, because a report's --columns can put the columns in
// any order. Each column up to the last one a tool has a cell for (toolHasCell) gets the tool's
// cell, blank for a column it has none for, such as COST before METHOD. The trailing text is the
// next cell, the row's last, and spans the columns after it. The pane's columns come in catalog
// order, where the tool's columns come first, so there it spans from the first column after
// DURATION, as toolCells says. When the last column is one of the tool's, nothing is left to span
// and the trailing text goes in Dropped.
func toolCellsAligned(cols []eventColumn, cc cellContext, tr eventRow, now time.Time, align bool) (table.Row, table.SearchRow) {
	t := tr.tool
	// The model writes the name and the preview, so a control rune must not reach the terminal.
	name, trailing := sanitizeLabel(t.Name), sanitizeLabel(t.trailing(now))
	last := -1
	for i, c := range cols {
		if toolHasCell(c.id) {
			last = i
		}
	}
	row := make(table.Row, 0, last+2)
	var sr table.SearchRow
	named := false
	for _, c := range cols[:last+1] {
		var v string
		switch c.id {
		case colIndex:
			// Also under a sort: the tool rows stay under their exchange (#1805).
			if v = "┣⚒"; tr.last {
				v = "┗⚒"
			}
		case colTime:
			v = t.Start.Format("15:04:05.00")
		case colDir:
			if cc.row.event.Subagent != "" && cc.m.subagentBlocks != nil {
				v = "│"
			}
		case colMethod:
			v, named = name, true
		case colPlugin, colStatus, colDuration:
			switch {
			case cc.row.event.Imported():
				v = importedNA
			case c.id == colStatus:
				v = t.status()
			case c.id == colDuration:
				v = t.durationCell(now)
			}
		}
		if align {
			v = c.align(v)
		}
		row = append(row, v)
	}
	if last+1 < len(cols) {
		row = append(row, trailing)
	} else if trailing != "" {
		sr.Dropped = append(sr.Dropped, trailing)
	}
	if !named {
		sr.Dropped = append(sr.Dropped, name)
	}
	if t.Preview != "" {
		sr.Dropped = append(sr.Dropped, sanitizeLabel(t.Preview))
	}
	return row, sr
}
