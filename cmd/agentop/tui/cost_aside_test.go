package tui

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"

	"github.com/rossoctl/cortex/core/cost/event"
	"github.com/rossoctl/cortex/core/cost/usage"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
)

// A subscription session's COST is its API equivalent, labelled, in the longest form that fits;
// a mixed session shows its money, with the equivalent in the full text a search reads.
func TestSessionCostCell_LabelsWhatIsNotMoney(t *testing.T) {
	sub := usage.Counts{CostAPIEquivalentMicros: 32_160_000}
	mixed := usage.Counts{CostMicros: 1_200_000, CostAPIEquivalentMicros: 32_160_000}
	for _, tc := range []struct {
		name      string
		spend     int64
		c         usage.Counts
		budget    int
		withAside bool
		want      string
	}{
		{"wide", 0, sub, sessionsCostAsideWidth, false, "$32.16 API equiv"},
		{"narrow", 0, sub, 12, false, "$32.16 equiv"},
		{"too narrow", 0, sub, 5, false, emptyCell},
		{"large, narrow", 0, usage.Counts{CostAPIEquivalentMicros: 132_160_000}, agentsCostWidth, false, "$132 equiv"},
		{"whole dollars", 0, usage.Counts{CostAPIEquivalentMicros: 1_234_560_000}, agentsCostWidth, false, "$1235 equiv"},
		{"shortest label", 0, usage.Counts{CostAPIEquivalentMicros: 1_234_560_000}, 10, false, "$1235 eq"},
		{"the larger figure", 0, usage.Counts{CostAPIEquivalentMicros: 1_000_000, CostUnknownMicros: 5_000_000}, 12, false, "$5 unknown"},
		{"mixed cell", 1_200_000, mixed, sessionsCostAsideWidth, false, "$1.20"},
		{"mixed full text", 1_200_000, mixed, noLimit, true, "$1.20 + $32.16 API equiv"},
	} {
		if got := sessionCostCell(tc.spend, tc.c, false, tc.budget, nil, tc.withAside); got != tc.want {
			t.Errorf("%s: cell = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The band shows a span's money, then its API equivalent beside it, and the drawer row puts the
// equivalent in its note, never in the amount.
func TestBandAndDrawer_ShowTheAPIEquivalentBesideTheMoney(t *testing.T) {
	c := usage.Counts{Requests: 3, CostMicros: 1_200_000, CostAPIEquivalentMicros: 32_160_000,
		PricedRequests: 3, PriceableRequests: 3}
	m := &model{}
	m.spend.chains[spanHour].snap = &usage.Snapshot{Window: "1h0m0s", Totals: c, Priced: true}
	if got, want := bandValue(m.spanReadings()[spanHour]), "$1.20 + $32.16 API equiv"; got != want {
		t.Errorf("band value = %q, want %q", got, want)
	}
	figs := drawerFigures(drawerRow{label: "claude-opus-5", counts: c})
	if last := figs[len(figs)-1].full; last != "+ $32.16 API equiv" {
		t.Errorf("drawer note = %q, want the API equivalent", last)
	}
	if figs[1].full != "$1.20" {
		t.Errorf("drawer amount = %q, want the money alone", figs[1].full)
	}
}

// An agent with only subscription traffic shows its API equivalent, labelled, not "$0.00".
func TestAgentCostCell_LabelsWhatIsNotMoney(t *testing.T) {
	c := usage.Counts{CostAPIEquivalentMicros: 32_160_000, PricedRequests: 2, PriceableRequests: 2}
	if got, want := agentCostCellIn(c, nil, nil, agentsCostWidth), "$32.16 equiv"; got != want {
		t.Errorf("cell = %q, want %q", got, want)
	}
}

// A clamped session's label keeps the marker that says its figure is a floor.
func TestSessionCostCell_KeepsTheClampMarker(t *testing.T) {
	c := usage.Counts{CostAPIEquivalentMicros: 32_160_000}
	if got := sessionCostCell(0, c, true, sessionsCostAsideWidth+len(partialMarker), nil, false); got != "$32.16 API equiv"+partialMarker {
		t.Errorf("cell = %q, want the label with %q", got, partialMarker)
	}
}

// COST widens only into slack: AGENT and UNITS keep their widths at every terminal width, and
// what COST gains comes out of TITLE's growth alone. With room to spare it takes the full label.
func TestSessionsColumns_CostWidensOnlyIntoSlack(t *testing.T) {
	for w := 80; w <= 200; w++ {
		without := fitTableColumns(sessionsColumnsWith(w, true, false, true, false), w)
		with := fitTableColumns(sessionsColumnsWith(w, true, false, true, true), w)
		for _, title := range []string{"AGENT", unitsColumnTitle} {
			if a, b := sessionsColumnWidth(with, title), sessionsColumnWidth(without, title); a != b {
				t.Fatalf("width %d: %s %d with the wider COST, %d without", w, title, a, b)
			}
		}
		if a, b := sessionsColumnWidth(with, "TITLE")+sessionsColumnWidth(with, "COST"),
			sessionsColumnWidth(without, "TITLE")+sessionsColumnWidth(without, "COST"); a != b {
			t.Fatalf("width %d: TITLE+COST %d with the wider COST, %d without", w, a, b)
		}
	}
	if got := sessionsColumnWidth(fitTableColumns(sessionsColumnsWith(200, true, false, true, true), 200), "COST"); got != sessionsCostAsideWidth {
		t.Errorf("COST = %d at 200 columns, want %d", got, sessionsCostAsideWidth)
	}
}

// A bucket folded into a session brings its non-money cost to that session's row too.
func TestFoldedFigures_CarryCostThatIsNotMoney(t *testing.T) {
	m := &model{sessions: []session.SessionSummary{{ID: "pending-1", CostAPIEquivalentMicros: 7_000, CostUnknownMicros: 3_000,
		LinkedTo: []session.PendingLink{{Session: "s1"}}, LinkedAll: true}}}
	if f := m.foldedFigures()["s1"]; f.apiEquivalentCost != 7_000 || f.unknownCost != 3_000 {
		t.Errorf("folded = %+v, want API equivalent 7000 and unknown 3000", f)
	}
}

// The band leaves the API equivalent off rather than drop a span for it, and shows it with room.
func TestSpendBand_DropsTheAsideBeforeASpan(t *testing.T) {
	s := bandSummary()
	s.Spans[spanToday].Aside, s.Spans[spanMonth].Aside = "$1270.72 API equiv", "$1270.72 API equiv"
	narrow := renderSpendBand(s, 80, false)[0]
	for span := spendSpan(0); span < numSpendSpans; span++ {
		if !strings.Contains(narrow, spendSpanDefs[span].label) {
			t.Errorf("80 columns: %q lost %s", narrow, spendSpanDefs[span].label)
		}
	}
	if strings.Contains(narrow, "API equiv") {
		t.Errorf("80 columns: %q kept an aside that does not fit beside every span", narrow)
	}
	if wide := renderSpendBand(s, 200, false)[0]; strings.Count(wide, "+ $1270.72 API equiv") != 2 {
		t.Errorf("200 columns: %q, want both asides", wide)
	}
}

// With room for some asides, the most valued spans keep theirs: THIS MONTH before 7 DAYS.
func TestSpendBand_KeepsTheMostValuedAsides(t *testing.T) {
	s := bandSummary()
	for span := range s.Spans {
		s.Spans[span].Aside = "$1266.72 API equiv"
	}
	band := renderSpendBand(s, 100, false)[0]
	for span := spendSpan(0); span < numSpendSpans; span++ {
		if !strings.Contains(band, spendSpanDefs[span].label) {
			t.Errorf("%q lost %s", band, spendSpanDefs[span].label)
		}
	}
	if !strings.HasSuffix(band, "+ $1266.72 API equiv") || strings.Count(band, "API equiv") == int(numSpendSpans) {
		t.Errorf("%q: want THIS MONTH's aside kept and some others dropped", band)
	}
}

// Where an aside would change which spans the band keeps, the aside goes and the span stays.
func TestSpendBand_AnAsideNeverChangesTheSpansKept(t *testing.T) {
	var s spendSummary
	for span := range s.Spans {
		s.Spans[span] = spanReading{Priced: true}
	}
	s.Spans[spanMonth].Aside = "$32.16 API equiv"
	if band := renderSpendBand(s, 20, false)[0]; !strings.Contains(band, spendSpanDefs[spanMonth].label) {
		t.Errorf("%q: want THIS MONTH, kept without its aside", band)
	}
}

// A clamped span's aside is a floor in every part, with the marker its money carries.
func TestSpanReadings_MarkEachPartOfAClampedAside(t *testing.T) {
	m := &model{}
	m.spend.chains[spanHour].snap = &usage.Snapshot{Window: "1h0m0s", Priced: true, Totals: usage.Counts{
		CostAPIEquivalentMicros: 32_160_000, CostUnknownMicros: 4_100_000, PricedRequests: 2, PriceableRequests: 2, Saturated: true}}
	got := bandValue(m.spanReadings()[spanHour])
	for _, want := range []string{damagedMarker + "$32.16 API equiv", damagedMarker + "$4.10 unknown billing"} {
		if !strings.Contains(got, want) {
			t.Errorf("band value = %q, want %q", got, want)
		}
	}
}

// A session whose only non-money cost is its keep-alive pings shows it, and so does its column.
func TestSessionCostCell_IncludesKeepAlive(t *testing.T) {
	c := usage.Counts{KeepAliveAPIEquivalentMicros: 2_000_000}
	if got := sessionCostCell(0, c, false, sessionsCostAsideWidth, nil, false); got != "$2.00 API equiv" {
		t.Errorf("cell = %q, want the pings' API equivalent", got)
	}
	m := &model{sessions: []session.SessionSummary{{ID: "s1", KeepAliveAPIEquivalentMicros: 2_000_000}}}
	if !m.sessionsListHasCostAside("", "") {
		t.Error("a session with only subscription pings does not widen COST")
	}
}

// A long unit is shortened to fit beside the label rather than the cell going blank.
func TestSessionCostCell_ShortensALongUnit(t *testing.T) {
	c := usage.Counts{CostUnknownMicros: 4_100_000}
	if got := sessionCostCell(0, c, false, 16, []string{"very-long-credit-unit"}, false); got == emptyCell || lipgloss.Width(got) > 16 {
		t.Errorf("cell = %q (%d wide), want a shortened unit within 16", got, lipgloss.Width(got))
	}
}

// The events pane labels an exchange's cost that is not money, and a subagent block's header
// adds it beside the money rather than into it.
func TestEventsPane_LabelsCostThatIsNotMoney(t *testing.T) {
	resp := func(basis string, usd float64) *pipeline.SessionEvent {
		raw, err := json.Marshal(event.Event{CostUSD: usd, Settled: true, Basis: basis})
		if err != nil {
			t.Fatal(err)
		}
		return &pipeline.SessionEvent{Phase: pipeline.SessionResponse, Plugins: map[string]json.RawMessage{event.Key: raw}}
	}
	if got := exchangeCostCell(eventRow{resp: resp(event.BasisSubscriptionEquivalent, 0.25)}); !strings.HasSuffix(got, " API equiv") {
		t.Errorf("exchange cell = %q, want it labelled API equiv", got)
	}
	if got := exchangeCostCell(eventRow{resp: resp(event.BasisUSD, 0.25)}); strings.Contains(got, "equiv") {
		t.Errorf("exchange cell = %q, want money unlabelled", got)
	}
	row := func(r *pipeline.SessionEvent) cellContext {
		return cellContext{row: eventRow{event: &pipeline.SessionEvent{Subagent: "a1"}, resp: r}}
	}
	b := (&model{}).collectSubagentBlocks([]cellContext{row(resp(event.BasisUSD, 1.2)), row(resp(event.BasisSubscriptionEquivalent, 32.16))})["a1"]
	b.msgs = 2
	if got := b.headerText("explore", false); !strings.HasSuffix(got, "$1.20 + $32.16 API equiv") {
		t.Errorf("block header = %q, want the API equivalent beside the money", got)
	}
	// With no money, the aside alone, as the sessions COST reads.
	none := (&model{}).collectSubagentBlocks([]cellContext{row(resp(event.BasisSubscriptionEquivalent, 32.16)), row(resp(event.BasisUnknown, 1.5))})["a1"]
	if got := none.headerText("explore", false); !strings.HasSuffix(got, "tok · $32.16 API equiv + $1.50 unknown billing") {
		t.Errorf("block header = %q, want the aside alone", got)
	}
}

// The Usage pane's COST shows the API equivalent beside the money, as the band does.
func TestRenderCostSummary_ShowsTheAPIEquivalent(t *testing.T) {
	snap := &usage.Snapshot{Priced: true, Totals: usage.Counts{CostMicros: 1_200_000, CostAPIEquivalentMicros: 32_160_000,
		PricedRequests: 2, PriceableRequests: 2}}
	if got := renderCostSummary(snap); !strings.Contains(got, "COST $1.20 + $32.16 API equiv") {
		t.Errorf("summary = %q, want the API equivalent beside the money", got)
	}
}

// Money and its aside share the cell where both fit, on the sessions and the Agents pane alike;
// an agent with only keep-alive cost that is not money shows it.
func TestCostCells_ShowBothWhereTheyFit(t *testing.T) {
	mixed := usage.Counts{CostMicros: 1_200_000, CostAPIEquivalentMicros: 4_000_000, PricedRequests: 2, PriceableRequests: 2}
	if got := sessionCostCell(1_200_000, mixed, false, 30, nil, false); got != "$1.20 + $4.00 API equiv" {
		t.Errorf("sessions cell = %q, want both", got)
	}
	if got := agentCostCellIn(mixed, nil, nil, 30); got != "$1.20 + $4.00 API equiv" {
		t.Errorf("agents cell = %q, want both", got)
	}
	if got := agentCostCellIn(usage.Counts{KeepAliveAPIEquivalentMicros: 2_000_000}, nil, nil, agentsCostWidth); got != "$2.00 equiv" {
		t.Errorf("agents cell = %q, want the pings' API equivalent", got)
	}
}

// A unit too long to leave the amount any room gives no cell, never the label alone.
func TestSessionCostCell_NeverTheLabelAlone(t *testing.T) {
	c := usage.Counts{CostUnknownMicros: 4_100_000}
	if got := sessionCostCell(0, c, false, 10, []string{"very-long-credit-unit"}, false); strings.TrimSpace(got) == "unknown" || strings.TrimSpace(got) == "eq" {
		t.Errorf("cell = %q, want an amount or the em dash", got)
	}
}

// A window in several units names its cost that is not money, with no amount.
func TestRenderCostSummary_NamesAsideInAMixedWindow(t *testing.T) {
	snap := &usage.Snapshot{Priced: true, Currencies: []string{"USD", "credits"}, Totals: usage.Counts{
		CostMicros: 1_200_000, CostAPIEquivalentMicros: 32_160_000, PricedRequests: 2, PriceableRequests: 2}}
	if got := renderCostSummary(snap); !strings.Contains(got, "+ API equiv") {
		t.Errorf("summary = %q, want the API equivalent named", got)
	}
}
