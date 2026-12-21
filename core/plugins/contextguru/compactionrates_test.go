package contextguru

import (
	"context"
	"testing"

	"github.com/rossoctl/cortex/core/cost/pricing"
	"github.com/rossoctl/cortex/core/pipeline"
)

// cortex#2190 item 6: apply.Opts.CompactionPoint, CompactionPointSource, SelfRates and RatesFor
// were never set in the contextguru plugin's apply.Opts literal (OnRequest). Without them a
// component scales against the window instead of where the client's own compaction acts
// (compactionpoint), and extract_llm treats its own-model call as unpriced instead of pricing it
// from Cortex's own rate table. Resolved through the library's own entry points
// (rossoctl/context-guru#1566 part 2, shipped in v0.7.12): lifecycle.CompactionSource.For and
// lifecycle.RequestRates. Cortex supplies only its window table and its pricer; the library does
// the rest.

func TestRequestRatesForUsesCortexRateTable(t *testing.T) {
	p := New()
	f := &fixedResolver{rates: ratesOf(3e-6, 3.75e-6, 0.3e-6, 15e-6)}
	p.rates = f
	pctx := anthropicPctx("api.anthropic.com", pipeline.AgentRoleMain)

	self, byModel := p.requestRatesFor(context.Background(), pctx)
	if self.Zero() {
		t.Fatal("requestRatesFor: zero self rates, want the fixed resolver's")
	}
	if self.Input != 3e-6 || self.Output != 15e-6 || self.CacheRead != 0.3e-6 || self.CacheWrite != 3.75e-6 {
		t.Errorf("self rates = %+v, want the fixed resolver's rates", self)
	}
	if f.gotEP != "api.anthropic.com" {
		t.Errorf("requestRatesFor resolved with endpoint %q, want pctx.Host", f.gotEP)
	}
	if byModel == nil {
		t.Fatal("requestRatesFor: nil RatesFor, want a lookup")
	}
	if got := byModel("claude-haiku-5"); got.Zero() {
		t.Error("RatesFor(\"claude-haiku-5\"): zero rates, want the fixed resolver's")
	}
}

// must-fix review on #2238: resolverPricer.Price used to flatten the card at promptTotal=0 and
// carry no Tiers, so a tiered model priced every component call at the base rate even above its
// long-context line — half, for claude-sonnet-4-5 above 200k. This drives the real bundled table
// (the same numbers the dashboard bills with) through requestRatesFor and checks the tier survives.
func TestRequestRatesForCarriesTheLongContextTier(t *testing.T) {
	tab, err := pricing.NewTable(pricing.Bundled())
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	p := New()
	p.rates = pricing.NewRegistry(tab)
	pctx := anthropicPctx("api.anthropic.com", pipeline.AgentRoleMain)
	pctx.Extensions.Inference.Model = "claude-sonnet-4-5"

	_, byModel := p.requestRatesFor(context.Background(), pctx)
	rates := byModel("claude-sonnet-4-5")
	if rates.Input != 3e-06 || rates.Output != 1.5e-05 {
		t.Fatalf("base rates = %+v, want the bundled base (3e-06 input, 1.5e-05 output)", rates)
	}
	line, ok := rates.LineBelow(300_000)
	if !ok || line != 200_000 {
		t.Fatalf("LineBelow(300000) = (%d, %v), want (200000, true) — the tier did not survive the adapter", line, ok)
	}
	above := rates.At(300_000)
	if above.Input != 6e-06 || above.Output != 2.25e-05 {
		t.Errorf("At(300000) = %+v, want the bundled long-context rate (6e-06 input, 2.25e-05 output)", above)
	}
}

func TestRequestRatesForWithNoResolverIsZero(t *testing.T) {
	p := New()
	pctx := anthropicPctx("api.anthropic.com", pipeline.AgentRoleMain)

	self, byModel := p.requestRatesFor(context.Background(), pctx)
	if !self.Zero() {
		t.Errorf("self rates with no pricing resolver = %+v, want zero", self)
	}
	if byModel == nil {
		t.Fatal("RatesFor must stay non-nil (lifecycle.RequestRates always returns a func for a non-nil Pricer)")
	}
	if got := byModel("claude-sonnet-5"); !got.Zero() {
		t.Errorf("RatesFor with no pricing resolver = %+v, want zero", got)
	}
}

func TestCompactionPointForWithNoModelIsUnknown(t *testing.T) {
	p := New()
	pctx := anthropicPctx("api.anthropic.com", pipeline.AgentRoleMain)
	pctx.Extensions.Inference.Model = ""

	point, source, _ := p.compactionPointFor(context.Background(), pctx, 0)
	if point != 0 || source != "" {
		t.Errorf("compactionPointFor with no model = (%d, %q), want (0, \"\")", point, source)
	}
}

func TestCompactionPointForResolvesFromTheWindowsChain(t *testing.T) {
	p := configured(t, `{"context_window":{"model_info":"off"}}`)
	pctx := anthropicPctx("api.anthropic.com", pipeline.AgentRoleMain)
	window, exact := p.windowFor(context.Background(), pctx)
	if window == 0 {
		t.Fatal("setup: windowFor resolved no window for claude-sonnet-5")
	}

	point, source, _ := p.compactionPointFor(context.Background(), pctx, window)
	if source == "" {
		t.Error("compactionPointFor: empty source for a known model, want a resolved source")
	}
	if point <= 0 {
		t.Errorf("compactionPointFor = %d, want a positive figure derived from window=%d (exact=%v)",
			point, window, exact)
	}
}
