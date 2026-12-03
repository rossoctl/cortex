package inference

import (
	accusage "github.com/rossoctl/accountant/host/usage"
	"github.com/rossoctl/cortex/core/internal/parsercommon"
	"github.com/tidwall/gjson"
)

// hostTiers delegates the token-tier read to accountant/host/usage.Parse, the shared,
// malformed-value-hardened reader all three dialects below now use for the fields it
// covers (Input/CacheRead/CacheWrite/CacheWrite1h/Output). Reasoning has no
// accountant/host/usage equivalent — each dialect still reads it on its own, from the
// same raw usage bytes, and ORs its own KindReasoning bit onto what this returns.
//
// raw must be the usage object's OWN bytes, not a value already decoded into a typed Go
// field: accountant/host/usage.Parse is itself the thing deciding what counts as a
// wrongly-typed or absent field (gjson-level leniency rules, accountant#185/#187), and a
// pre-decode into a strict Go int/string would already have discarded or miscoerced a
// malformed value before Parse ever saw it.
func hostTiers(raw []byte) parsercommon.TokenUsage {
	if len(raw) == 0 {
		return parsercommon.TokenUsage{}
	}
	t, _, _ := accusage.Parse(gjson.ParseBytes(raw))
	u := parsercommon.TokenUsage{
		Input:        int(t.FreshInput),
		CacheRead:    int(t.CacheRead),
		CacheWrite:   int(t.CacheWrite),
		CacheWrite1h: int(t.CacheWrite1h),
		Output:       int(t.Output),
	}
	if t.Present&accusage.KindFreshInput != 0 {
		u.Present |= parsercommon.KindInput
	}
	if t.Present&accusage.KindCacheRead != 0 {
		u.Present |= parsercommon.KindCacheRead
	}
	if t.Present&accusage.KindCacheWrite != 0 {
		u.Present |= parsercommon.KindCacheWrite
	}
	if t.Present&accusage.KindOutput != 0 {
		u.Present |= parsercommon.KindOutput
	}
	return u
}
