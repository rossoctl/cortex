package accounting

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/rossoctl/accountant"
	events "github.com/rossoctl/accountant/events"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/log/embedded"
)

// recordingLogger is a log.Logger that keeps every emitted record, mirroring the accountant/events
// package's own test helper of the same name (events/emitter_test.go) -- that one is unexported, so
// this package needs its own to drive events.New/events.WithNames the way eventsexport.Start does.
type recordingLogger struct {
	embedded.Logger
	records []log.Record
}

func (l *recordingLogger) Emit(_ context.Context, r log.Record)                { l.records = append(l.records, r) }
func (l *recordingLogger) Enabled(context.Context, log.EnabledParameters) bool { return true }

func stringAttr(r log.Record, key string) (string, bool) {
	var got string
	var ok bool
	r.WalkAttributes(func(kv attribute.KeyValue) bool {
		if string(kv.Key) == key {
			got, ok = kv.Value.AsString(), true
		}
		return true
	})
	return got, ok
}

// operatorsOf decodes acct.ops[] from r and returns each entry's "operator" value, in order.
func operatorsOf(t *testing.T, r log.Record) []string {
	t.Helper()
	raw, ok := stringAttr(r, "acct.ops")
	if !ok {
		return nil
	}
	var ops []map[string]any
	if err := json.Unmarshal([]byte(raw), &ops); err != nil {
		t.Fatalf("acct.ops is not valid JSON: %v (%s)", err, raw)
	}
	out := make([]string, len(ops))
	for i, op := range ops {
		out[i], _ = op["operator"].(string)
	}
	return out
}

// TestEventNamesRoundTripsRealOperators is the regression accountant-side-agent's task exists for:
// before eventsexport.Start passed EventNames() (or anything) to events.WithNames, Names{} was the
// zero value, and the accountant/events module replaced EVERY operator with "other" (E1,
// docs/events/events.md §8) -- a real downloaded event showed acct.ops[].operator "other" for every
// op, despite context-guru's own components having clearly run. This drives the real events.New +
// events.WithNames(EventNames()) path (not just a helper in isolation) with operators Cortex itself
// actually books (core/accounting/host.go's "cortex.model", core/plugins/toolprune's "tool-prune"),
// and confirms a name outside the allowlist still becomes "other" -- the allowlist narrows, it does
// not disable E1.
func TestEventNamesRoundTripsRealOperators(t *testing.T) {
	l := &recordingLogger{}
	h, err := events.NewHasher(make([]byte, 32), "study1")
	if err != nil {
		t.Fatalf("NewHasher: %v", err)
	}
	p, err := events.NewProducer("00000000000000000000000000000001", "cortex", "1.2.3")
	if err != nil {
		t.Fatalf("NewProducer: %v", err)
	}
	e, err := events.New(l, h, p, events.WithNames(EventNames()))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { e.Close() })

	e.Request(events.Request{Result: &accountant.Result{Ops: []accountant.PricedOp{
		{OpID: "1", Kind: accountant.KindRewrite, Operator: "tool-prune"},
		{OpID: "2", Kind: accountant.KindSetting, Operator: "cortex.model"},
		{OpID: "3", Kind: accountant.KindSpend, Operator: KeeperOperator},
		{OpID: "4", Kind: accountant.KindSpend, Operator: "context-guru"},
		{OpID: "5", Kind: accountant.KindRewrite, Operator: "some-plugin-nobody-named"},
	}}})

	if len(l.records) != 1 {
		t.Fatalf("got %d records, want 1", len(l.records))
	}
	got := operatorsOf(t, l.records[0])
	want := []string{"tool-prune", "cortex.model", KeeperOperator, "context-guru", "other"}
	if len(got) != len(want) {
		t.Fatalf("operators = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("op %d: operator = %q, want %q", i, got[i], want[i])
		}
	}
}

// TestEventNamesIncludesPluginRegistrations checks cortexPlugins against the strings
// core/plugins/*/plugin.go actually hand to plugins.RegisterPlugin: core/accounting cannot import
// core/plugins (an import cycle), so there is no compiled check like
// core/plugins/contextguru's TestComponentsCoverTheRegistry; this test is the closest substitute,
// spelling out each real RegisterPlugin string as its own entry so a renamed plugin shows up as a
// one-line diff here instead of a silent drift.
func TestEventNamesIncludesPluginRegistrations(t *testing.T) {
	want := map[string]bool{
		"a2a-parser": true, "context-guru": true, "cpex": true, "evolve": true, "ibac": true,
		"inference-parser": true, "inference-router": true, "lineage-telemetry": true,
		"jwt-validation": true, "litellm-budget-track": true, "session-budget": true,
		"sparc": true, "static-inject": true, "token-broker": true, "token-exchange": true,
		"mcp-parser": true, "opa": true, "token-exchange-aiac": true, "script": true,
	}
	names := EventNames()
	if len(names.Plugins) != len(want) {
		t.Errorf("EventNames().Plugins has %d entries, want %d: %v", len(names.Plugins), len(want), names.Plugins)
	}
	for _, n := range names.Plugins {
		if !want[n] {
			t.Errorf("EventNames().Plugins has %q, not a known RegisterPlugin string", n)
		}
		delete(want, n)
	}
	for n := range want {
		t.Errorf("EventNames().Plugins is missing %q", n)
	}
}
