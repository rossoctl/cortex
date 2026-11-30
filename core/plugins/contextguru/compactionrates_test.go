package contextguru

import (
	"context"
	"testing"

	"github.com/rossoctl/cortex/core/pipeline"
)

// cortex#2190 item 6: apply.Opts.CompactionPoint, CompactionPointSource, SelfRates and RatesFor
// were never set in the contextguru plugin's apply.Opts literal (OnRequest). Without them a
// component scales against the window instead of where the client's own compaction acts
// (compactionpoint), and extract_llm treats its own-model call as unpriced instead of pricing it
// from Cortex's own rate table (dispatcher.Price's card).

func TestSelfRatesForUsesCortexRateTable(t *testing.T) {
	p := New()
	f := &fixedResolver{rates: ratesOf(3e-6, 3.75e-6, 0.3e-6, 15e-6)}
	p.rates = f
	pctx := anthropicPctx("api.anthropic.com", pipeline.AgentRoleMain)

	got := p.selfRatesFor(pctx)
	if got.Zero() {
		t.Fatal("selfRatesFor: zero rates, want the fixed resolver's")
	}
	if got.Input != 3e-6 || got.Output != 15e-6 || got.CacheRead != 0.3e-6 || got.CacheWrite != 3.75e-6 {
		t.Errorf("selfRatesFor = %+v, want the fixed resolver's rates", got)
	}
	if f.gotEP != "api.anthropic.com" {
		t.Errorf("selfRatesFor resolved with endpoint %q, want pctx.Host", f.gotEP)
	}
}

func TestSelfRatesForWithNoResolverIsZero(t *testing.T) {
	p := New()
	pctx := anthropicPctx("api.anthropic.com", pipeline.AgentRoleMain)
	if got := p.selfRatesFor(pctx); !got.Zero() {
		t.Errorf("selfRatesFor with no pricing resolver = %+v, want zero", got)
	}
}

func TestRatesForModelLooksUpAnyNamedModelFromTheSameCard(t *testing.T) {
	p := New()
	f := &fixedResolver{rates: ratesOf(1e-6, 1e-6, 1e-7, 5e-6)}
	p.rates = f
	pctx := anthropicPctx("api.anthropic.com", pipeline.AgentRoleMain)

	ratesFor := p.ratesForModel(pctx)
	got := ratesFor("claude-haiku-5")
	if got.Zero() {
		t.Fatal("ratesForModel: zero rates for a named model, want the fixed resolver's")
	}
	if f.gotEP != "api.anthropic.com" {
		t.Errorf("ratesForModel resolved with endpoint %q, want pctx.Host", f.gotEP)
	}
}

func TestCompactionPointForWithNoWindowsResolverIsUnknown(t *testing.T) {
	p := New()
	pctx := anthropicPctx("api.anthropic.com", pipeline.AgentRoleMain)
	point, source := p.compactionPointFor(context.Background(), pctx, 0)
	if point != 0 || source != "" {
		t.Errorf("compactionPointFor with no windows resolver = (%d, %q), want (0, \"\")", point, source)
	}
}

func TestCompactionPointForResolvesFromTheWindowsChain(t *testing.T) {
	p := configured(t, `{"context_window":{"model_info":"off"}}`)
	pctx := anthropicPctx("api.anthropic.com", pipeline.AgentRoleMain)
	window, exact := p.windowFor(context.Background(), pctx)
	if window == 0 {
		t.Fatal("setup: windowFor resolved no window for claude-sonnet-5")
	}

	point, source := p.compactionPointFor(context.Background(), pctx, window)
	if source == "" {
		t.Error("compactionPointFor: empty source for a known model, want a resolved source")
	}
	if point <= 0 {
		t.Errorf("compactionPointFor = %d, want a positive figure derived from window=%d (exact=%v)",
			point, window, exact)
	}
}
