package tui

import (
	"strings"
	"testing"

	"github.com/rossoctl/cortex/core/cost/usage"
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
