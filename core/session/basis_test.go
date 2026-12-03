package session

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/cost/event"
	"github.com/rossoctl/cortex/core/pipeline"
)

// A session's CostMicros is money only: its subscription request's cost is CostAPIEquivalentMicros
// and its unknown-billing one's CostUnknownMicros, and a trim takes each back out of its own field.
func TestSessionSummary_SplitsCostByBasis(t *testing.T) {
	st := New(5*time.Minute, 2, 0)
	defer st.Close()
	add := func(basis string) {
		st.Append("s1", pipeline.SessionEvent{Phase: pipeline.SessionResponse,
			Plugins: costRecord(t, event.Event{CostUSD: 0.25, Settled: true, Basis: basis})})
	}
	add(event.BasisUSD)
	if got := summaryOf(t, st, "s1").CostMicros; got != 250_000 {
		t.Fatalf("CostMicros = %d after the usd request, want 250000", got)
	}
	// The cap of 2 trims the usd request.
	add(event.BasisSubscriptionEquivalent)
	add(event.BasisUnknown)
	s := summaryOf(t, st, "s1")
	if s.CostMicros != 0 || s.CostAPIEquivalentMicros != 250_000 || s.CostUnknownMicros != 250_000 {
		t.Errorf("cost = money %d, API equivalent %d, unknown %d; want 0, 250000, 250000",
			s.CostMicros, s.CostAPIEquivalentMicros, s.CostUnknownMicros)
	}
}

// Every figure a fold keeps survives session.json, so a resumed fold reports what the whole one
// does. The keep-alive figures are the resident entry's own (Store.AddKeepAlive), not a fold's.
func TestSummaryFold_EveryFigureResumesFromJSON(t *testing.T) {
	f := NewSummaryFold()
	v := reflect.ValueOf(&f.avoided.Figures).Elem()
	for i := 0; i < v.NumField(); i++ {
		v.Field(i).SetInt(int64(i + 1))
	}
	got := roundTrip(t, f).avoided.Figures
	g := reflect.ValueOf(got)
	for i := 0; i < g.NumField(); i++ {
		name := g.Type().Field(i).Name
		if strings.HasPrefix(name, "KeepAlive") {
			continue
		}
		if g.Field(i).Int() != int64(i+1) {
			t.Errorf("%s came back %d, want %d: session.json does not carry it", name, g.Field(i).Int(), i+1)
		}
	}
}
