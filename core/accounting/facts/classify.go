// Package facts classifies which LLM provider a request went to. The cache-facts table it used to
// also hold (accountant.EntryFacts for a provider and model) now lives in the shared
// github.com/rossoctl/accountant/host/providerfacts package (accountant#150). Classify stays here:
// it keys on Cortex's own wire-dialect path table (wire.FormatOf), a host concept the shared
// package does not read for itself.
package facts

import (
	"github.com/rossoctl/accountant/host/providerfacts"
	"github.com/rossoctl/cortex/core/accounting/wire"
)

// Provider is the wire dialect a request's prompt cache follows. It is an alias of
// providerfacts.Provider, the shared type: Cortex's own Classify produces it, and
// providerfacts.For reads it. The alias keeps the exported ReadSetsTTLFunc signature (which names
// facts.Provider) stable for callers outside this repo.
type Provider = providerfacts.Provider

// ProviderUnknown, ProviderAnthropic and ProviderOpenAI name the shared providerfacts rows under
// Cortex's own long-standing names, so existing call sites and the ReadSetsTTLFunc contract do not
// change.
const (
	ProviderUnknown   = providerfacts.Unknown
	ProviderAnthropic = providerfacts.Anthropic
	ProviderOpenAI    = providerfacts.OpenAI
)

// Classify says which provider's cache rules apply to a request, from its path alone. It uses
// wire.FormatOf, so this package and wire share one path table and cannot disagree. Like the
// proxy (explicitBreakpointProvider / modelinfo.HonoursCacheControl), it goes by the wire dialect,
// never by the hostname: a gateway that fronts several providers (LiteLLM, OpenRouter, Azure)
// still speaks one dialect, and the dialect decides the cache rules.
//
// An unrecognized path is ProviderUnknown whatever the request's destination, even a host whose
// name contains "anthropic" or "openai", because a host name does not say which wire dialect the
// request uses.
//
// A Chat or Responses body that carries cache_control marks (which Cortex's chat decoder, LiteLLM
// and OpenRouter accept for Claude models) still gets OpenAI cache facts (LifetimeUnknown),
// although wire.Parse finds its breakpoints. The proxy has the same gap.
func Classify(path string) Provider {
	switch format, ok := wire.FormatOf(path); {
	case !ok:
		return ProviderUnknown
	case format == wire.FormatAnthropic:
		return ProviderAnthropic
	case format == wire.FormatChat, format == wire.FormatResponses:
		return ProviderOpenAI
	default:
		return ProviderUnknown
	}
}
