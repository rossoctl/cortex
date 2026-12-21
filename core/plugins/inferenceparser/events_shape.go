package inferenceparser

import (
	events "github.com/rossoctl/accountant/events"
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
