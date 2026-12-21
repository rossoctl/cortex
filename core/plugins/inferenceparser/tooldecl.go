package inferenceparser

import (
	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/eventfacts"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/cortex/core/accounting/wire"
	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/pipeline"
)

// This file adapts context-guru's eventfacts.BuildToolDecls (accountant#85/#150's shared
// implementation, github.com/rossoctl/context-guru/eventfacts/tooldecl.go) to this call site's own
// inputs, so tools.decl/.decl_known (docs/events/events.md §6.5.2) are built by the SAME code
// context-guru's own accrec package uses for its own proxy, rather than a second, independently
// maintained copy. Context Guru's own tooldefer constants (ClientSearchName/SearchName/SearchType)
// and the toolnames package they come from are imported by eventfacts itself now, so this package
// no longer hand-copies them.

// toolDeclFacts builds tools.decl and tools.decl_known for pctx. inf is the already-parsed
// client extension (nil when this request's dialect was not one InferenceParser reads, in which
// case there is no reliable tool list either, and the whole group is reported unknown).
func toolDeclFacts(pctx *pipeline.Context, inf *model.InferenceExtension) (decls []events.ToolDecl, known bool) {
	if inf == nil {
		return nil, false
	}
	// wire.FormatOf's ok is ignored here on purpose: its zero value, wire.FormatAnthropic, maps
	// below to schema.WireAnthropic, the same Anthropic-shaped arm eventfacts' own tooldecl.go
	// switch falls to for an unrecognized wire string -- this matches dialectFor's sibling
	// behavior for the SAME unrecognized-path case, not a guess.
	format, _ := wire.FormatOf(pctx.Path)
	return eventfacts.BuildToolDecls(schemaWireForFormat(format), pctx.ClientBody(), pctx.Body)
}

// schemaWireForFormat maps wire.FormatOf's Format to context-guru's schema package's own wire
// string (schema.WireAnthropic/WireOpenAI/WireResponses), the dialect spelling eventfacts itself
// reads. wire.Format's zero value (FormatAnthropic) and any value this switch does not name both
// take the default arm, matching the Format zero value's own fall-through behavior.
func schemaWireForFormat(format wire.Format) string {
	switch format {
	case wire.FormatChat:
		return schema.WireOpenAI
	case wire.FormatResponses:
		return schema.WireResponses
	default:
		return schema.WireAnthropic
	}
}
