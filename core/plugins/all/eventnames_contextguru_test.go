//go:build include_plugin_contextguru

package all

import (
	"context"
	"strings"
	"testing"

	"github.com/rossoctl/accountant"
	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/cortex/core/accounting"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/log/embedded"
)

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

// TestContextGuruEventNamesRoundTripsRealOperators drives the real events.New + events.WithNames
// path with the SAME merge cmd/cortex's buildEventNames makes (core/accounting.EventNames() plus
// ContextGuruEventNames()), on three real operators: a registered component (components.Names()'s
// first entry, prefixed), OpTailBreakpoint (an operator outside the registry, also prefixed), and
// OpKeeper, which must round-trip BARE ("keeper") -- core/accounting.EventNames names it
// unprefixed, and ContextGuruEventNames deliberately leaves it out (see its own comment), so only
// the merge proves the two sides agree on PingOperator's one name.
func TestContextGuruEventNamesRoundTripsRealOperators(t *testing.T) {
	compNames := components.Names()
	if len(compNames) == 0 {
		t.Fatal("components.Names() is empty; nothing registered this component package")
	}
	comp := accwire.Operator(compNames[0])
	tailBP := accwire.Operator(accwire.OpTailBreakpoint)

	cortexNames := accounting.EventNames()
	cgNames := ContextGuruEventNames()
	names := events.Names{Operators: append(append([]string(nil), cortexNames.Operators...), cgNames.Operators...)}

	l := &recordingLogger{}
	h, err := events.NewHasher(make([]byte, 32), "study1")
	if err != nil {
		t.Fatalf("NewHasher: %v", err)
	}
	p, err := events.NewProducer("00000000000000000000000000000001", "context-guru-proxy", "1.2.3")
	if err != nil {
		t.Fatalf("NewProducer: %v", err)
	}
	e, err := events.New(l, h, p, events.WithNames(names))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { e.Close() })

	e.Request(events.Request{Result: &accountant.Result{Ops: []accountant.PricedOp{
		{OpID: "1", Kind: accountant.KindRewrite, Operator: comp},
		{OpID: "2", Kind: accountant.KindRewrite, Operator: tailBP},
		{OpID: "3", Kind: accountant.KindSpend, Operator: accwire.OpKeeper},
	}}})

	if len(l.records) != 1 {
		t.Fatalf("got %d records, want 1", len(l.records))
	}
	raw, ok := stringAttr(l.records[0], "acct.ops")
	if !ok {
		t.Fatal("acct.ops attribute is absent")
	}
	for _, want := range []string{comp, tailBP, accwire.OpKeeper} {
		if !strings.Contains(raw, `"operator":"`+want+`"`) {
			t.Errorf("acct.ops does not carry operator %q as itself (not relabeled \"other\"): %s", want, raw)
		}
	}
}
