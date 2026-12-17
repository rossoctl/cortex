// Package wire reads an inference request body into the shape github.com/rossoctl/accountant
// hashes: tools, then system, then messages, one []byte per position, in the provider's cache
// order (accountant/docs/cortex-wiring.md W6.3). The parse itself is accountant/host/wire's: both
// hosts built this logic independently before accountant#150, and this package now calls the
// shared one rather than keep its own copy. What stays here is Cortex-specific: Format and
// FormatOf, which this package needs to classify a path but host/wire does not (it detects the
// body's own shape instead, W6.3).
package wire

import (
	"github.com/rossoctl/accountant"
	hostwire "github.com/rossoctl/accountant/host/wire"
	"github.com/rossoctl/cortex/core/parse/inference"
)

// Format is the wire shape of an inference request body: which top-level fields hold its tools,
// system prompt and conversation turns.
type Format int

const (
	FormatAnthropic Format = iota // POST /v1/messages: tools, system, messages
	FormatChat                    // POST /v1/chat/completions: tools, messages (no top-level system)
	FormatResponses               // POST /v1/responses: tools, instructions, input
)

// FormatOf reports the wire format of an inference endpoint from its path, by calling
// core/parse/inference's ProtocolFor rather than re-deriving the path suffixes: that is the
// function the request parser and translator already use to decide a path's dialect, and a
// second, narrower table here previously disagreed with it on endpoints such as Azure's
// /openai/deployments/<d>/chat/completions and Codex's /backend-api/codex/responses.
//
// ok is false when the path has no translation protocol: legacy completions (/v1/completions,
// /v1/engines/<id>/completions) included, deliberately — Cortex's parser does accept and forward
// them, but their body has no messages array and never carries cache_control, so this package has
// no positions to read and no mark to find either way. A caller that wants a cost record for
// those requests regardless (as the proxy's provider-based classification does) must get it some
// other way; this package stays silent on them rather than fabricate a Format for a body shape it
// cannot parse.
func FormatOf(path string) (Format, bool) {
	switch inference.ProtocolFor(path) {
	case inference.ProtocolAnthropicMessages:
		return FormatAnthropic, true
	case inference.ProtocolChatCompletions:
		return FormatChat, true
	case inference.ProtocolResponses:
		return FormatResponses, true
	}
	return 0, false
}

// Parse splits raw into the sections accountant.NewBody wants, and lists its cache breakpoints.
// f is not used to pick which top-level fields are read: host/wire.Parse detects the body's own
// shape (does it have a messages array, or an input array/string instead), not the endpoint it
// arrived on (W6.3). f stays a parameter for symmetry with FormatOf and for a caller that wants to
// record which endpoint this body came from.
func Parse(f Format, raw []byte) (accountant.Body, []accountant.Breakpoint, error) {
	return hostwire.Parse(raw)
}

// ParseCounted is Parse with the host's token count for each thinking block (accountant design
// D16, rossoctl/cortex#2280 item 4). count looks up a block by its signature's (or
// redacted_thinking data's) accountant.OpaqueKey; a block with a known count is priced at it, and
// one with none keeps the fixed price. A nil count is Parse: no block is counted.
func ParseCounted(f Format, raw []byte, count accountant.OpaqueCount) (accountant.Body, []accountant.Breakpoint, error) {
	return hostwire.ParseCounted(raw, count)
}

// AllMarksAsk1h reports whether raw has at least one cache_control mark and every one of them
// asks for the 1h tier; see host/wire.AllMarksAsk1h for the full rule. providerfacts.For uses it for the
// "is this whole entry 1h" question W6.4's entryFacts answers.
//
// Cortex's own prior copy of this check read the raw top-level tools/system/messages keys
// directly, so it missed every mark of a Responses body (whose content sits in input instead) —
// the same gap context-guru's proxy had before accountant#158 fixed it there. host/wire.Parse's
// own scan folds the Responses pair in first, so this now agrees with Parse and with facts.For on
// a Responses body too (fixes rossoctl/cortex#2272, bug 1 of 2).
func AllMarksAsk1h(raw []byte) bool {
	return hostwire.AllMarksAsk1h(raw)
}
