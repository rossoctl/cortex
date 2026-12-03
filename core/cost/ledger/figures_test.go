package ledger

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/cost/event"
	"github.com/rossoctl/cortex/core/cost/usage"
	"github.com/rossoctl/cortex/core/pipeline"
)

// The accountant's figures reach the durable row (design §5.9, §5.7a): penalty beside the gross
// saving, the usage-limit units of a subscription saving, an unknown one apart, and each plugin
// spend by basis — and they come back from the file as written.
func TestRow_PenaltyMicrosRoundTrip(t *testing.T) {
	dir := t.TempDir()
	w := newTestWriter(t, dir, func() time.Time { return at })
	e := costedEvent(t, "api.anthropic.com", "claude-opus-5", 0.25, 100, 10)
	rec, err := json.Marshal(event.Event{
		CostUSD: 0.25, Settled: true, Provenance: "configured", Source: event.SourceUsageFallback,
		Avoided: []event.Saving{
			{Component: "context-guru.mask", Basis: event.BasisUSD, USD: 0.01, PenaltyUSD: 0.03},
			{Component: "tool-prune", Basis: event.BasisSubscriptionEquivalent, USD: 1, Units: 4.5, PenaltyUnits: 0.5},
			{Component: "tool-prune", Basis: event.BasisUnknown, USD: 0.2},
		},
		Spends: []event.SpendRecord{{Basis: event.BasisUSD, USD: 0.004}, {Basis: event.BasisSubscriptionEquivalent, Units: 2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.Plugins[event.Key] = rec
	w.Record("s1", e)
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	rows := readAllRows(t, dir)
	if len(rows) != 1 {
		t.Fatalf("%d rows, want 1", len(rows))
	}
	r := rows[0]
	if r.AvoidedMicros != 10_000 || r.PenaltyMicros != 30_000 {
		t.Errorf("avoided/penalty = %d/%d, want 10000/30000: gross, a net of -20000 kept as two figures",
			r.AvoidedMicros, r.PenaltyMicros)
	}
	if r.AvoidedUnits != 4_500 || r.PenaltyUnits != 500 || r.AvoidedUnknownMicros != 200_000 {
		t.Errorf("units %d/%d, unknown %d; want 4500/500 milli-units and 200000", r.AvoidedUnits, r.PenaltyUnits, r.AvoidedUnknownMicros)
	}
	if r.PluginSpendMicros != 4_000 || r.PluginSpendUnits != 2_000 || r.CostMicros != 250_000 {
		t.Errorf("plugin spend %d micros / %d units, cost %d; want 4000, 2000 and the request's own 250000",
			r.PluginSpendMicros, r.PluginSpendUnits, r.CostMicros)
	}
	if r.Requests != 1 {
		t.Errorf("Requests = %d, want 1", r.Requests)
	}
}

// A row written before these fields existed reads them as 0.
func TestRow_AnOldRowReadsTheNewFieldsAsZero(t *testing.T) {
	const old = `{"at":"2026-11-01T10:00:00Z","endpoint":"e","model":"m","requests":3,"costMicros":900,"avoidedMicros":120}`
	var r Row
	if err := json.Unmarshal([]byte(old), &r); err != nil {
		t.Fatal(err)
	}
	if r.AvoidedMicros != 120 || r.PenaltyMicros != 0 || r.AvoidedUnits != 0 || r.PenaltyUnits != 0 ||
		r.AvoidedUnknownMicros != 0 || r.PluginSpendMicros != 0 || r.KeepAliveMicros != 0 || r.KeepAlivePings != 0 {
		t.Errorf("old row = %+v, want the new fields zero and the old ones as written", r.Counts)
	}
}

// A keep-alive ping's record writes a row that counts the ping and its spend apart from the
// agent's requests: KeepAlivePings and KeepAliveMicros, with no Requests, tokens or cost.
func TestRow_AKeepAlivePingIsItsOwnColumn(t *testing.T) {
	dir := t.TempDir()
	w := newTestWriter(t, dir, func() time.Time { return at })
	rec, err := json.Marshal(event.Event{CostUSD: 0.002, Settled: true, Provenance: "configured", Purpose: event.PurposeKeepAlive})
	if err != nil {
		t.Fatal(err)
	}
	w.Record("s1", &pipeline.SessionEvent{
		At: at, Phase: pipeline.SessionResponse, StatusCode: 200, Host: "api.anthropic.com",
		Inference: &pipeline.InferenceExtension{Model: "claude-opus-5", InputTokens: 3, CacheReadTokens: 20_000, OutputTokens: 1},
		Plugins:   map[string]json.RawMessage{event.Key: rec},
	})
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	rows := readAllRows(t, dir)
	if len(rows) != 1 {
		t.Fatalf("%d rows, want 1", len(rows))
	}
	r := rows[0]
	if r.KeepAlivePings != 1 || r.KeepAliveMicros != 2_000 {
		t.Errorf("keep-alive = %d pings, %d micros; want 1 and 2000", r.KeepAlivePings, r.KeepAliveMicros)
	}
	if r.Requests != 0 || r.CostMicros != 0 || r.Tokens != 0 || r.PricedRequests != 0 || r.PriceableRequests != 0 {
		t.Errorf("a ping reached the request figures: %+v", r.Counts)
	}
}

// A keep-alive ping that priced nothing still counts as a ping, as it does in the ring: dropping
// it made window=today read fewer pings than window=1h (review finding).
func TestRow_AnUnpricedKeepAlivePingIsCounted(t *testing.T) {
	dir := t.TempDir()
	w := newTestWriter(t, dir, func() time.Time { return at })
	rec, err := json.Marshal(event.Event{Purpose: event.PurposeKeepAlive})
	if err != nil {
		t.Fatal(err)
	}
	w.Record("s1", &pipeline.SessionEvent{
		At: at, Phase: pipeline.SessionResponse, StatusCode: 200, Host: "api.anthropic.com",
		Plugins: map[string]json.RawMessage{event.Key: rec},
	})
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	rows := readAllRows(t, dir)
	if len(rows) != 1 {
		t.Fatalf("%d rows, want 1", len(rows))
	}
	r := rows[0]
	if r.KeepAlivePings != 1 || r.KeepAliveMicros != 0 {
		t.Errorf("keep-alive = %d pings, %d micros; want 1 and 0", r.KeepAlivePings, r.KeepAliveMicros)
	}
	if r.Requests != 0 || r.PricedRequests != 0 || r.PriceableRequests != 0 {
		t.Errorf("an unpriced ping reached the request figures: %+v", r.Counts)
	}
}

// A keep-alive ping on a subscription login is not money: its row books the ping and its
// usage-limit units, with the API-equivalent dollars beside them, and nothing in KeepAliveMicros.
// An unknown-billing ping is shown apart. Both still count in KeepAlivePings.
func TestRow_ANonUSDPingBooksNoMoney(t *testing.T) {
	for _, tc := range []struct {
		basis                  string
		micros, units, unknown int64
		apiEquivalent          int64
	}{
		{event.BasisSubscriptionEquivalent, 0, 1500, 0, 2000},
		{event.BasisUnknown, 0, 0, 2000, 0},
	} {
		dir := t.TempDir()
		w := newTestWriter(t, dir, func() time.Time { return at })
		rec, err := json.Marshal(event.Event{CostUSD: 0.002, Settled: true, Provenance: "configured",
			Purpose: event.PurposeKeepAlive, Basis: tc.basis, Units: 1.5, Estimated: true})
		if err != nil {
			t.Fatal(err)
		}
		w.Record("s1", &pipeline.SessionEvent{
			At: at, Phase: pipeline.SessionResponse, StatusCode: 200, Host: "api.anthropic.com",
			Inference: &pipeline.InferenceExtension{Model: "claude-opus-5", InputTokens: 3, CacheReadTokens: 20_000, OutputTokens: 1},
			Plugins:   map[string]json.RawMessage{event.Key: rec},
		})
		if err := w.Flush(); err != nil {
			t.Fatal(err)
		}
		rows := readAllRows(t, dir)
		if len(rows) != 1 {
			t.Fatalf("%s: %d rows, want 1", tc.basis, len(rows))
		}
		r := rows[0]
		if r.KeepAlivePings != 1 || r.KeepAliveMicros != tc.micros || r.KeepAliveUnits != tc.units ||
			r.KeepAliveUnknownMicros != tc.unknown || r.KeepAliveAPIEquivalentMicros != tc.apiEquivalent {
			t.Errorf("%s: keep-alive = pings %d, micros %d, units %d, unknown %d, API equivalent %d; want 1, %d, %d, %d, %d",
				tc.basis, r.KeepAlivePings, r.KeepAliveMicros, r.KeepAliveUnits, r.KeepAliveUnknownMicros,
				r.KeepAliveAPIEquivalentMicros, tc.micros, tc.units, tc.unknown, tc.apiEquivalent)
		}
		if r.Requests != 0 || r.CostMicros != 0 {
			t.Errorf("%s: a ping reached the request figures: %+v", tc.basis, r.Counts)
		}
	}
}

// A keep-alive ping's row books the record's figures once, beside its own spend: a saving on the
// ping's record is counted once, not twice and not dropped.
func TestRow_AKeepAlivePingsFiguresAreBookedOnce(t *testing.T) {
	dir := t.TempDir()
	w := newTestWriter(t, dir, func() time.Time { return at })
	rec, err := json.Marshal(event.Event{CostUSD: 0.002, Settled: true, Provenance: "configured", Purpose: event.PurposeKeepAlive,
		Avoided: []event.Saving{{Component: "keeper", Basis: event.BasisUSD, USD: 0.0005}}})
	if err != nil {
		t.Fatal(err)
	}
	w.Record("s1", &pipeline.SessionEvent{
		At: at, Phase: pipeline.SessionResponse, StatusCode: 200, Host: "api.anthropic.com",
		Inference: &pipeline.InferenceExtension{Model: "claude-opus-5", InputTokens: 3, CacheReadTokens: 20_000, OutputTokens: 1},
		Plugins:   map[string]json.RawMessage{event.Key: rec},
	})
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	rows := readAllRows(t, dir)
	if len(rows) != 1 {
		t.Fatalf("%d rows, want 1", len(rows))
	}
	if r := rows[0]; r.AvoidedMicros != 500 || r.KeepAliveMicros != 2_000 || r.KeepAlivePings != 1 {
		t.Errorf("row = avoided %d, keep-alive %d micros, %d pings; want 500, 2000, 1", r.AvoidedMicros, r.KeepAliveMicros, r.KeepAlivePings)
	}
}

// A request's cost is money only on basis "usd" or none (a row written before the split): a
// subscription request's goes to CostAPIEquivalentMicros, an unknown one's to CostUnknownMicros,
// and neither enters the tier mix or marks the money inexact. The ring books the same record into
// the same fields.
func TestRow_RequestCostFollowsItsBasis(t *testing.T) {
	for _, tc := range []struct {
		basis                    string
		money, equivalent, unkwn int64
	}{
		{"", 3000, 0, 0},
		{event.BasisUSD, 3000, 0, 0},
		{event.BasisSubscriptionEquivalent, 0, 3000, 0},
		{event.BasisUnknown, 0, 0, 3000},
	} {
		dir := t.TempDir()
		w := newTestWriter(t, dir, func() time.Time { return at })
		ring := usage.New(usage.WithClock(func() time.Time { return at }))
		rec, err := json.Marshal(event.Event{CostUSD: 0.003, Settled: true, Provenance: "configured", Basis: tc.basis,
			Tiers: &event.TierCost{Input: 0.001, Output: 0.002}, Incomplete: true, IncompleteReason: "output_uncounted"})
		if err != nil {
			t.Fatal(err)
		}
		e := &pipeline.SessionEvent{
			At: at, Phase: pipeline.SessionResponse, StatusCode: 200, Host: "api.anthropic.com",
			Inference: &pipeline.InferenceExtension{Model: "claude-opus-5", InputTokens: 200, OutputTokens: 80},
			Plugins:   map[string]json.RawMessage{event.Key: rec},
		}
		w.Record("s1", e)
		ring.Record("s1", e)
		if err := w.Flush(); err != nil {
			t.Fatal(err)
		}
		rows := readAllRows(t, dir)
		if len(rows) != 1 {
			t.Fatalf("basis %q: %d rows, want 1", tc.basis, len(rows))
		}
		tot := ring.Snapshot(10*usage.BucketWidth, usage.BucketWidth, "", usage.GroupNone).Totals
		for src, c := range map[string]usage.Counts{"ledger": rows[0].Counts, "ring": tot} {
			if c.CostMicros != tc.money || c.CostAPIEquivalentMicros != tc.equivalent || c.CostUnknownMicros != tc.unkwn {
				t.Errorf("basis %q, %s: cost = money %d, API equivalent %d, unknown %d; want %d, %d, %d", tc.basis, src,
					c.CostMicros, c.CostAPIEquivalentMicros, c.CostUnknownMicros, tc.money, tc.equivalent, tc.unkwn)
			}
			if hasMix := c.InputCostMicros != 0 || c.OutputCostMicros != 0; hasMix != (tc.money != 0) {
				t.Errorf("basis %q, %s: tier mix %d/%d, want it only beside money", tc.basis, src, c.InputCostMicros, c.OutputCostMicros)
			}
			if inexact := c.IncompleteRequests == 1; inexact != (tc.money != 0) {
				t.Errorf("basis %q, %s: IncompleteRequests = %d, want it only beside money", tc.basis, src, c.IncompleteRequests)
			}
			if c.PricedRequests != 1 {
				t.Errorf("basis %q, %s: PricedRequests = %d, want 1", tc.basis, src, c.PricedRequests)
			}
		}
	}
}
