package accounting

import (
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/cortex/core/cost/pricing"
	"github.com/rossoctl/cortex/core/cost/settle"
	"github.com/rossoctl/cortex/core/pipeline"
)

// USD prices tokens of one tier with the process rate table, at the rates the request landed on:
// its endpoint, its model and its prompt total, so a long-context premium applies (design §5.6).
// It is the one pricing function of the accountant's figures: the ledger's savings and the
// metrics pricer both call it, so the two cannot price one token differently.
//
// estimated is true when the rate is a starting point rather than a fact about the account
// (pricing.ProvBundled), or when there is no rate at all (pricing.ProvNone, or the tier is unset —
// the figure is then 0). Zero tokens price at 0 and are not an estimate of anything.
//
// TierOutput is priced like any other tier; the library's TierTokens have no output, so only a
// host's own model calls reach it.
//
// Cache write 1h tokens are a SUBSET of CacheWrite and have no Tier of their own (see
// pricing.Tier's doc), so they are priced by USD1h, not this function.
func USD(r pricing.Resolver, endpoint, model string, promptTotal int, t pricing.Tier, tokens int64) (usd float64, estimated bool) {
	if tokens == 0 {
		return 0, false
	}
	if r == nil {
		return 0, true
	}
	rates, prov := r.Resolve(endpoint, model, promptTotal)
	if prov == pricing.ProvNone {
		return 0, true
	}
	estimated = prov == pricing.ProvBundled
	rate, ok := rates.For(t)
	if !ok {
		return 0, true
	}
	return float64(tokens) * rate, estimated
}

// USD1h is USD for 1-hour-TTL cache-write tokens, which price at pricing.Rates.CacheWrite1hRate
// rather than at a Tier's flat rate — see pricing.Tier's doc for why that rate has no Tier of its
// own. estimated is additionally true when CacheWrite1hRate itself falls back to the 5m rate.
func USD1h(r pricing.Resolver, endpoint, model string, promptTotal int, tokens int64) (usd float64, estimated bool) {
	if tokens == 0 {
		return 0, false
	}
	if r == nil {
		return 0, true
	}
	rates, prov := r.Resolve(endpoint, model, promptTotal)
	if prov == pricing.ProvNone {
		return 0, true
	}
	estimated = prov == pricing.ProvBundled
	rate, ok, est1h := rates.CacheWrite1hRate(settle.IsAnthropicModel(model))
	estimated = estimated || est1h
	if !ok {
		return 0, true
	}
	return float64(tokens) * rate, estimated
}

// TierUSD prices the library's tokens by tier with USD: Input at TierInput, CacheWrite5m at
// TierCacheWrite, CacheWrite1h via USD1h, CacheRead at TierCacheRead. It is estimated when any
// tier that holds tokens is. The tiers are summed in dollars only; tokens of different tiers are
// never added together (R52).
//
// A negative count (a CacheEffect's Net can have one) prices negative.
func TierUSD(r pricing.Resolver, endpoint, model string, promptTotal int, tt accountant.TierTokens) (float64, bool) {
	var total float64
	var estimated bool
	for _, p := range []struct {
		tier   pricing.Tier
		tokens int
	}{
		{pricing.TierInput, tt.Input},
		{pricing.TierCacheWrite, tt.CacheWrite5m},
		{pricing.TierCacheRead, tt.CacheRead},
	} {
		usd, est := USD(r, endpoint, model, promptTotal, p.tier, int64(p.tokens))
		total += usd
		estimated = estimated || est
	}
	usd1h, est1h := USD1h(r, endpoint, model, promptTotal, int64(tt.CacheWrite1h))
	total += usd1h
	estimated = estimated || est1h
	return total, estimated
}

// tierRate is the rate of one token of tier t at the endpoint, the model and the prompt total:
// USD, or USD1h for TierCacheWrite1h, which has no pricing.Tier of its own. An unknown tier has
// no rate: (0, true), "no money, and estimated".
func tierRate(r pricing.Resolver, endpoint, model string, promptTotal int, t accountant.Tier) (float64, bool) {
	if t == accountant.TierCacheWrite1h {
		return USD1h(r, endpoint, model, promptTotal, 1)
	}
	tier, ok := pricingTier(t)
	if !ok {
		return 0, true
	}
	return USD(r, endpoint, model, promptTotal, tier, 1)
}

// sizedRates is the ledger's accountant.SizedPricer: tierRate at one endpoint, at the prompt size
// accountant.Figure asks for. Figure asks for two sizes on a request: the size without the
// operations for what they saved, and the billed size for what they caused (rossoctl/cortex#2135).
type sizedRates struct {
	r        pricing.Resolver
	endpoint string
}

func (s sizedRates) PriceAt(model string, _ time.Time, t accountant.Tier, req accountant.RequestContext) (float64, bool) {
	return tierRate(s.r, s.endpoint, model, int(req.PromptTokens), t)
}

// CostFigure is the dollars of one billed request, for cost.amount/.estimated/.provenance/
// .currency (accountant/events §6.7). It is always modelled from this host's own rate table
// (accountant.RequestCost), never a figure read off the provider's response — this host has no
// such figure at hand for the primary inference call (unlike litellm-budget-track's
// core/cost/event.Event, a different producer for a different gateway's header).
type CostFigure struct {
	// USD is the request's whole bill — input, cache and output tokens — at the endpoint, model
	// and prompt size it landed on. See accountant.RequestCost's own doc for the formula.
	USD float64
	// Estimated is true when RequestCost priced any tier from a rate it could not back with a
	// fact about the account (pricing.ProvBundled), same rule as USD/TierUSD above.
	Estimated bool
	// Provenance is pricing.Provenance.String() for the (endpoint, model) pair: "authoritative",
	// "configured", "discovered" or "bundled". Spelled identically to cost.provenance's own enum
	// (docs/events/events.md §6.7), so the caller passes it through unchanged.
	Provenance string
	// Currency is the unit USD is denominated in: "usd" for the default (pricing.UnitOf's own
	// convention leaves the default empty; this folds that back to "usd" because cost.currency
	// must be present whenever the record has a money field, which CostFigure always does).
	Currency string
}

// RequestCostUSD prices pctx's whole request with RequestCostUSD's own host rate table, for
// cost.amount and its siblings (accountant/events §6.7, accountant#150). ok is false when h has
// no Pricer (h.resolver is nil, docs/metrics/metrics.md's R47 host-gives-a-Pricer rule), pctx has
// no inference usage to price, or the resolver has no rate at all for the request's (endpoint,
// model) pair (pricing.ProvNone) -- a model this deployment never priced gets no fabricated
// figure, not a confident zero.
//
// Model, host (the redirect target when a plugin redirected, same rule as Host.Savings) and the
// prompt size (pricing.UsageFromInference's PromptTotal, the same size TierUSD and Figure price
// the request at) come from pctx exactly as Host.Savings reads them, so a request's cost.amount
// and its savings/spend figures are never priced at two different sizes.
func (h *Host) RequestCostUSD(pctx *pipeline.Context) (CostFigure, bool) {
	if h == nil || h.resolver == nil || pctx == nil {
		return CostFigure{}, false
	}
	inf := pctx.Extensions.Inference
	if inf == nil {
		return CostFigure{}, false
	}
	host := pctx.Host
	if _, redirected, ok := pctx.RedirectTarget(); ok {
		host = redirected
	}
	promptTotal := pricing.UsageFromInference(inf).PromptTotal()
	_, prov := h.resolver.Resolve(host, inf.Model, promptTotal)
	if prov == pricing.ProvNone {
		return CostFigure{}, false
	}
	usd, estimated := accountant.RequestCost(accountant.RequestCostInput{
		Model: inf.Model,
		Billed: accountant.Usage{Input: inf.InputTokens, CacheRead: inf.CacheReadTokens,
			CacheWrite: inf.CacheWriteTokens, CacheWrite1h: inf.CacheWrite1hTokens},
		Output:       inf.OutputTokens,
		PromptTokens: int64(promptTotal),
	}, sizedRates{r: h.resolver, endpoint: host})
	currency := pricing.UnitOf(h.resolver, host, inf.Model)
	if currency == "" {
		currency = "usd"
	}
	return CostFigure{USD: usd, Estimated: estimated, Provenance: prov.String(), Currency: currency}, true
}
