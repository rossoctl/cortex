package tui

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"

	"github.com/rossoctl/cortex/cmd/agentop/money"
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

// A clamped session's label is a floor in every part, beside money or alone.
func TestSessionCostCell_KeepsTheClampMarker(t *testing.T) {
	both := usage.Counts{CostAPIEquivalentMicros: 32_160_000, CostUnknownMicros: 4_100_000}
	for _, tc := range []struct {
		spend int64
		want  string
	}{
		{0, "$32.16" + partialMarker + " API equiv + $4.10" + partialMarker + " unknown billing"},
		{1_200_000, "$1.20" + partialMarker + " + $32.16" + partialMarker + " API equiv + $4.10" + partialMarker + " unknown billing"},
	} {
		if got := sessionCostCell(tc.spend, both, true, 80, nil, false); got != tc.want {
			t.Errorf("spend %d: cell = %q, want %q", tc.spend, got, tc.want)
		}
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
		KeepAliveAPIEquivalentMicros: 2_000, KeepAliveUnknownMicros: 1_000,
		LinkedTo: []session.PendingLink{{Session: "s1"}}, LinkedAll: true}}}
	if f := m.foldedFigures()["s1"]; f.apiEquivalentCost != 7_000 || f.unknownCost != 3_000 ||
		f.keepAliveAPIEquivalent != 2_000 || f.keepAliveUnknown != 1_000 {
		t.Errorf("folded = %+v, want the requests' and the pings' API equivalent and unknown cost", f)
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

// A span's aside carries its money's markers in every part: the floor of a clamped figure and the
// partial mark of a window past retention. A span in several units names it with no amount.
func TestSpanReadings_MarkEachPartOfTheAside(t *testing.T) {
	c := usage.Counts{CostAPIEquivalentMicros: 32_160_000, CostUnknownMicros: 4_100_000, PricedRequests: 2, PriceableRequests: 2}
	clamped := c
	clamped.Saturated = true
	for _, tc := range []struct {
		name string
		snap usage.Snapshot
		want []string
	}{
		{"clamped", usage.Snapshot{Totals: clamped}, []string{damagedMarker + "$32.16 API equiv", damagedMarker + "$4.10 unknown billing"}},
		{"past retention", usage.Snapshot{Totals: c, DaysOutsideRetention: 3}, []string{"$32.16" + partialMarker + " API equiv", "$4.10" + partialMarker + " unknown billing"}},
		{"several units", usage.Snapshot{Totals: c, Currencies: []string{"USD", "credits"}}, []string{"API equiv, unknown billing"}},
	} {
		m := &model{}
		snap := tc.snap
		snap.Window, snap.Priced = "1h0m0s", true
		m.spend.chains[spanHour].snap = &snap
		if got := m.spanReadings()[spanHour].Aside; !containsAll(got, tc.want) {
			t.Errorf("%s: aside = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func containsAll(s string, subs []string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}
	return true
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
	if got := b.headerText("explore", false, 0); !strings.HasSuffix(got, "$1.20 + $32.16 API equiv") {
		t.Errorf("block header = %q, want the API equivalent beside the money", got)
	}
	// With no money, the aside alone, as the sessions COST reads.
	none := (&model{}).collectSubagentBlocks([]cellContext{row(resp(event.BasisSubscriptionEquivalent, 32.16)), row(resp(event.BasisUnknown, 1.5))})["a1"]
	if got := none.headerText("explore", false, 0); !strings.HasSuffix(got, "tok · $32.16 API equiv + $1.50 unknown billing") {
		t.Errorf("block header = %q, want the aside alone", got)
	}
}

// The Agents pane's cost cell: a subscription-only agent's API equivalent, one with only
// subscription pings, and one with money and API equivalent, which share the cell where both fit.
func TestAgentCostCell_LabelsWhatIsNotMoney(t *testing.T) {
	for _, tc := range []struct {
		name   string
		c      usage.Counts
		budget int
		want   string
	}{
		{"subscription only", usage.Counts{CostAPIEquivalentMicros: 32_160_000, PricedRequests: 2, PriceableRequests: 2}, agentsCostWidth, "$32.16 equiv"},
		{"pings only", usage.Counts{KeepAliveAPIEquivalentMicros: 2_000_000}, agentsCostWidth, "$2.00 equiv"},
		{"money and API equivalent", usage.Counts{CostMicros: 1_200_000, CostAPIEquivalentMicros: 4_000_000, PricedRequests: 2, PriceableRequests: 2}, 30, "$1.20 + $4.00 API equiv"},
		{"several units", usage.Counts{CostMicros: 1_200_000, CostAPIEquivalentMicros: 4_000_000, PricedRequests: 2, PriceableRequests: 2}, 30, money.Mixed + " + API equiv"},
	} {
		units := []string(nil)
		if tc.name == "several units" {
			units = []string{"USD", "credits"}
		}
		if got := agentCostCellIn(tc.c, units, nil, tc.budget); got != tc.want {
			t.Errorf("%s: cell = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A unit too long for the column is shortened at every width, down to the em dash, and the cell
// is never the label alone.
func TestSessionCostCell_FitsALongUnit(t *testing.T) {
	c := usage.Counts{CostUnknownMicros: 4_100_000}
	for w := 9; w <= 16; w++ {
		got := sessionCostCell(0, c, false, w, []string{"very-long-credit-unit"}, false)
		if lipgloss.Width(got) > w || got == emptyCell || !strings.ContainsAny(got, "0123456789") {
			t.Errorf("width %d: cell = %q, want an amount within the width", w, got)
		}
	}
}

// The Usage pane's COST shows the API equivalent beside the money, and in a window of several
// units, which has no amount, names it.
func TestRenderCostSummary_ShowsTheAPIEquivalent(t *testing.T) {
	c := usage.Counts{CostMicros: 1_200_000, CostAPIEquivalentMicros: 32_160_000, PricedRequests: 2, PriceableRequests: 2}
	for _, tc := range []struct {
		units []string
		want  string
	}{
		{nil, "COST $1.20 + $32.16 API equiv"},
		{[]string{"USD", "credits"}, "+ API equiv"},
	} {
		if got := renderCostSummary(&usage.Snapshot{Priced: true, Currencies: tc.units, Totals: c}); !strings.Contains(got, tc.want) {
			t.Errorf("units %v: summary = %q, want %q", tc.units, got, tc.want)
		}
	}
}
