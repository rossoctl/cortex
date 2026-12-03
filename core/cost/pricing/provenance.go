package pricing

// Provenance says where a rate came from, so every reported figure carries its
// own credibility instead of looking equally authoritative either way.
//
// Ordered by precedence: a higher value wins a resolution. That is the whole
// reason these are ranked rather than named — see Table.Resolve.
type Provenance int

const (
	// ProvNone means no rate was found. The request is unpriced, which is not the
	// same as free.
	ProvNone Provenance = iota
	// ProvBundled is the price table shipped in the binary. A starting point that
	// needs no configuration, not a fact about the operator's account.
	ProvBundled
	// ProvDiscovered is a rate learned from the gateway itself rather than configured.
	//
	// NOTHING PRODUCES THIS TODAY. Fetching rates from LiteLLM's /model/info was
	// designed and prototyped, then dropped: it would have bought avoiding the
	// transcription of three numbers that change on the order of months, and cost a
	// virtual key to mint and mount, an outbound dependency, and a refresh loop.
	// Pinning a gateway in `pricing:` does the same job in eight lines of YAML.
	//
	// The level remains because the precedence is the durable part — a rate learned
	// from a gateway should beat the shipped table and lose to an operator's explicit
	// override — so anything that later learns rates from one has a defined place to
	// land. See provenance_ordering_test.go.
	ProvDiscovered
	// ProvConfigured is an explicit pricing.endpoints[].models entry. An override
	// is an override, so it outranks a fetched value.
	ProvConfigured
	// ProvAuthoritative is a real observed cost for one request — LiteLLM's
	// X-Litellm-Response-Cost or its -Original variant. Not a rate but a settled
	// figure, so it never appears in a rate table and bypasses Cost entirely.
	// NewTable rejects it.
	ProvAuthoritative
)

func (p Provenance) String() string {
	switch p {
	case ProvBundled:
		return "bundled"
	case ProvDiscovered:
		return "discovered"
	case ProvConfigured:
		return "configured"
	case ProvAuthoritative:
		return "authoritative"
	default:
		return "none"
	}
}

// Resolver hands out rates for a request. An interface so a plugin can be tested
// against a fixed table, and so discovery (phase 7) can wrap a Table rather than
// reach inside it.
//
// promptTotal is the request's prompt-side token count: the returned Rates are
// already flattened through Rates.At for that size, so a caller cannot forget to
// apply a long-context premium.
type Resolver interface {
	Resolve(endpoint, model string, promptTotal int) (Rates, Provenance)
	// CurrencyFor is the unit a figure for this pair is denominated in, never empty.
	//
	// ON THIS INTERFACE RATHER THAN AN OPTIONAL ONE TYPE-ASSERTED FOR, deliberately. An optional
	// interface degrades silently to USD when an implementer forgets it, and "silently labelled
	// dollars" is the exact defect the unit was added to prevent — a credits figure summed into a
	// dollar total. Here the compiler asks every implementer the question instead.
	CurrencyFor(endpoint, model string) string
}

// RawResolver is the optional capability a Resolver implements to hand back its Rates
// unflattened — Thresholds included — for a caller that needs the tier boundaries
// themselves rather than the one tier a known prompt size picks (for example, building
// another host's own tiered-price shape from this card). Optional, unlike CurrencyFor
// above: a Resolver without it still answers through Resolve's one flattened tier, which
// is the behavior every such caller had before this interface existed.
type RawResolver interface {
	ResolveRaw(endpoint, model string) (Rates, Provenance)
}

// ProvenanceFromString is the inverse of String, for a level that has been through JSON.
//
// False for anything unrecognized rather than defaulting: provenance decides precedence and
// drives WarnIfUnpinned, so a silent fallback to a valid-looking level would either suppress
// a warning an operator needs or outrank a rate they configured.
func ProvenanceFromString(s string) (Provenance, bool) {
	for _, p := range []Provenance{ProvNone, ProvBundled, ProvDiscovered, ProvConfigured, ProvAuthoritative} {
		if p.String() == s {
			return p, true
		}
	}
	return ProvNone, false
}
