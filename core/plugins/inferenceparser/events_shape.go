package inferenceparser

import (
	"github.com/rossoctl/accountant"
	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/eventfacts"
	"github.com/rossoctl/context-guru/schema"
)

// This file adapts context-guru's eventfacts.BuildMessageShape (accountant#85/#150's shared
// implementation, github.com/rossoctl/context-guru/eventfacts/shape.go) to route.dialect's own
// spelling (events_emit.go's dialectFor: "messages"/"chat"/"responses"), so the §6.5 message-shape
// counts (<copy>.msg.*/.blk.*/.tool_result.*/.opaque_bytes) are built by the SAME code
// context-guru's own accrec package uses for its own proxy, rather than a second, independently
// maintained copy that classified only the Anthropic "messages" dialect.
//
// messageShapeFacts classifies raw, a wire-format request body, into the §6.5 message-shape
// counts. dialect is route.dialect's own spelling; any value this adapter does not recognize --
// including "", the value a path wire.FormatOf could not identify maps to -- has no schema wire
// string to try, and reads as absent (Parsed=false, §7 E4), not a guess.
func messageShapeFacts(raw []byte, dialect string) events.MessageShape {
	wire, ok := schemaWireForDialect(dialect)
	if !ok {
		return events.MessageShape{}
	}
	return eventfacts.BuildMessageShape(wire, raw)
}

// clientBodyFacts is body.in's A-sourced piece (§6.5): raw's accountant.Body (per-section
// count/bytes/media_bytes/max_bytes, via accountant's own hashing) and its cache-mark
// breakpoints. accwire.For picks the wire by sniffing raw itself (a top-level "messages" array,
// or an "input" array/string), the same detection context-guru's own accrec.FallbackBody uses --
// no route.dialect lookup needed here, unlike messageShapeFacts' H-sourced block counts, which
// classify by a block vocabulary that does depend on the dialect. A nil OpaqueCount (no host
// thinking-token table) still hashes and sizes every position correctly (accwire.Wire.Parse's own
// doc comment): it only means an opaque (thinking-signature) position prices at the fixed rate
// instead of a measured one, which does not matter here since body.in is read for its counts and
// byte sums, never priced. raw with no messages/input array (or invalid JSON) gives the zero
// Body (0 positions in every section), the correct "no conversation" answer, not a guess.
func clientBodyFacts(raw []byte) (accountant.Body, []accountant.Breakpoint) {
	if len(raw) == 0 {
		return accountant.Body{}, nil
	}
	return accwire.For(raw).Parse(raw, nil)
}

// schemaWireForDialect maps route.dialect's own spelling to context-guru's schema package's own
// wire string (schema.WireAnthropic/WireOpenAI/WireResponses), the dialect spelling eventfacts
// itself reads.
func schemaWireForDialect(dialect string) (string, bool) {
	switch dialect {
	case "messages":
		return schema.WireAnthropic, true
	case "chat":
		return schema.WireOpenAI, true
	case "responses":
		return schema.WireResponses, true
	default:
		return "", false
	}
}
