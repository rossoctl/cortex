package inferenceparser

import (
	"strings"

	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/cortex/core/accounting/wire"
	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/tidwall/gjson"
)

// This file builds tools.decl and tools.decl_known (docs/events/events.md §6.5.2) for
// emitRequestEvent. tools.decl is one list: one map per tool declaration in the CLIENT body, in
// order, then one map per declaration the forwarded body carries that the client body does not
// name ("added"). The forwarded body has no list of its own, so this is the one place that
// reads both: pctx.ClientBody() (the request exactly as the client sent it, kept by Pipeline.Run
// because this pipeline has an accountant) and pctx.Body (the body as it stands after every
// OnRequest plugin — including context-guru's tool deferral — has had its turn, since SetBody
// mutates pctx.Body in place; core/accounting/host.go reads the same field as "the forwarded
// body" at billing time).
//
// This mirrors context-guru's own accrec.BuildToolDecls (github.com/rossoctl/context-guru/
// accrec/tooldecl.go), which solves the identical problem for that proxy's own request/response
// pair. The two hosts have separate wire-dialect helpers (context-guru's schema package vs this
// module's core/accounting/wire), so the logic is duplicated here rather than shared, but the
// shape — walk the client tools array, then the forwarded one for anything new — is the same.

// mcpToolPrefix is the established convention this codebase already uses (core/contentexport/
// toolnames.go) to name an MCP tool: mcp__<server>__<tool>. A name in this shape is never a
// built-in, whatever agent.Client says, so this check runs first.
const mcpToolPrefix = "mcp__"

// These three mirror context-guru's own tooldefer package constants (github.com/rossoctl/
// context-guru/tooldefer: ClientSearchName in clientsearch.go, SearchName/SearchType in
// tooldefer.go). They are declared locally, not imported, so that this package -- and every
// profile that links it, such as envoy and cpex, which deliberately build without context-guru's
// engine for binary size (core/plugins/all/plugins_contextguru.go) -- does not pull in
// tooldefer's own dependency closure (modernc.org/sqlite and the rest) just for three string
// literals. Keep these in sync with tooldefer's values by hand; nothing enforces it mechanically.
const (
	// tooldeferClientSearchName is tooldefer.ClientSearchName: the client-side tool search tool
	// context-guru adds when it defers tools (ClientSearchName in clientsearch.go).
	tooldeferClientSearchName = "context_guru_tools"
	// tooldeferSearchName is tooldefer.SearchName: the name of the Anthropic provider-hosted
	// bm25 tool search context-guru asks for (SearchName in tooldefer.go).
	tooldeferSearchName = "tool_search_tool_bm25"
	// tooldeferSearchType is tooldefer.SearchType: that tool's type (SearchType in tooldefer.go).
	tooldeferSearchType = "tool_search_tool_bm25_20251119"
)

// toolDeclFacts builds tools.decl and tools.decl_known for pctx. inf is the already-parsed
// client extension (nil when this request's dialect was not one InferenceParser reads, in which
// case there is no reliable tool list either, and the whole group is reported unknown).
//
// Coverage: every CLIENT-declared tool gets state sent (forwarded unchanged), deferred (the
// forwarded entry carries defer_loading — context-guru's tooldefer package, same field
// tooldefer/apply.go writes), or removed (no matching forwarded entry); every tool the FORWARDED
// body carries that the client body does not name gets state added (a host-added tool, such as
// context-guru's own client-side tool search). ToolDeclsKnown is true whenever the client body
// parsed as JSON, even when it declared zero tools (that is "known: no tools", not "unknown" —
// docs/events/events.md §6.5.2's own tools.decl_known rule).
//
// KNOWN GAP: kind classifies "builtin" through agent.Client.IsBuiltinTool, which (today) only
// recognizes Claude Code's own manifest names (see github.com/rossoctl/context-guru/agent/
// rules.go — the method ignores its receiver and always checks against Claude Code's list). A
// Codex or Bob built-in tool name is reported kind "custom" here, even though
// Names.BuiltinTools (core/sessionexport.AllBuiltinToolNames, wired at cmd/cortex/accounting.go)
// is wider and still lets the events module emit that name in clear. kind and the name-exposure
// decision are independent fields of one event (the module decides name on its own allowlist,
// never from kind), so this does not leak anything; it only means a non-Claude built-in's kind
// undercounts as "custom" rather than "builtin" until agent.Client grows a per-client list.
func toolDeclFacts(pctx *pipeline.Context, inf *model.InferenceExtension) (decls []events.ToolDecl, known bool) {
	if inf == nil {
		return nil, false
	}
	clientRaw := pctx.ClientBody()
	if !gjson.ValidBytes(clientRaw) {
		return nil, false
	}
	format, _ := wire.FormatOf(pctx.Path) // unrecognized falls to the Anthropic-shaped default arm below, same as dialectFor
	client := agent.Identify(pctx.Headers)

	clientArr := gjson.GetBytes(clientRaw, "tools").Array()
	forwardedRaw := pctx.Body
	forwardDropped := forwardedRaw == nil
	forwardedArr := gjson.GetBytes(forwardedRaw, "tools").Array()

	forwardedByName := make(map[string]gjson.Result, len(forwardedArr))
	for _, f := range forwardedArr {
		if n := toolDeclName(format, f); n != "" {
			forwardedByName[n] = f
		}
	}

	seen := make(map[string]bool, len(clientArr))
	for _, t := range clientArr {
		name, schemaJSON, kind, search := toolDeclShape(format, t, client)
		if name == "" {
			continue // an entry this host cannot name at all: never key it by a guess
		}
		seen[name] = true
		d := events.ToolDecl{
			Name: name, SchemaJSON: schemaJSON, Kind: kind, Search: search,
			Bytes: len(t.Raw),
		}
		switch {
		case forwardDropped:
			// No forwarded body to compare against (a defensive fallback this host does not hit
			// today: InferenceParser's own ReadsBody:true keeps NeedsRequestBody true for every
			// pipeline that reaches this call site, so pctx.Body is populated). The client's own
			// body is the best evidence available, so every declared tool reads as sent.
			d.State = "sent"
		default:
			if f, ok := forwardedByName[name]; ok {
				if f.Get("defer_loading").Bool() {
					d.State = "deferred"
				} else {
					d.State = "sent"
				}
			} else {
				d.State = "removed"
			}
		}
		decls = append(decls, d)
	}
	for _, f := range forwardedArr {
		name := toolDeclName(format, f)
		if name == "" || seen[name] {
			continue
		}
		_, schemaJSON, kind, search := toolDeclShape(format, f, client)
		decls = append(decls, events.ToolDecl{
			Name: name, SchemaJSON: schemaJSON, Kind: kind, Search: search,
			Bytes: len(f.Raw), State: "added",
		})
	}
	return decls, true
}

// toolDeclName reads just the name of one dialect's tools[] entry, the same field toolDeclShape
// uses, so toolDeclFacts can build its forwarded-by-name lookup without the rest of the shape.
func toolDeclName(format wire.Format, t gjson.Result) string {
	switch format {
	case wire.FormatChat:
		return t.Get("function.name").Str
	case wire.FormatResponses:
		if typ := t.Get("type").Str; typ != "" && typ != "function" {
			return typ
		}
		return t.Get("name").Str
	default: // Anthropic, and anything this parser treats as Anthropic-shaped
		if typ := t.Get("type").Str; typ != "" && typ != "custom" {
			if n := t.Get("name").Str; n != "" {
				return n
			}
			return typ
		}
		return t.Get("name").Str
	}
}

// toolDeclShape reads one dialect's tools[] entry into (name, schemaJSON, kind, search).
//
// A client-defined tool (Chat Completions' function wrapper; Responses' flat type:"function"
// entry, or no type at all; Anthropic's name+input_schema entry with no type, or type:"custom")
// carries a real input schema and gets kind mcp/builtin/custom by name. A provider-hosted server
// tool (Anthropic's bash_*/computer_*/text_editor_*/web_search_* types; a Responses entry whose
// type is not "function") chooses its own behavior by type, not a schema the client wrote, so it
// has no SchemaJSON and always gets kind "other" — never "custom", since the client did not
// define it, and never "builtin"/"mcp", which are about names a CLIENT ships or installs.
func toolDeclShape(format wire.Format, t gjson.Result, client agent.Client) (name, schemaJSON, kind string, search bool) {
	var typ string
	switch format {
	case wire.FormatChat:
		fn := t.Get("function")
		name, schemaJSON = fn.Get("name").Str, fn.Get("parameters").Raw
	case wire.FormatResponses:
		if typ = t.Get("type").Str; typ != "" && typ != "function" {
			name = typ
			return name, "", "other", isToolSearch(format, client, name, typ)
		}
		name, schemaJSON = t.Get("name").Str, t.Get("parameters").Raw
	default: // Anthropic, and anything this parser treats as Anthropic-shaped
		if typ = t.Get("type").Str; typ != "" && typ != "custom" {
			name = t.Get("name").Str
			if name == "" {
				name = typ
			}
			return name, "", "other", isToolSearch(format, client, name, typ)
		}
		name, schemaJSON = t.Get("name").Str, t.Get("input_schema").Raw
	}
	if name == "" {
		return "", "", "", false
	}
	switch {
	case strings.HasPrefix(name, mcpToolPrefix):
		kind = "mcp"
	case client.IsBuiltinTool(name):
		kind = "builtin"
	default:
		kind = "custom"
	}
	return name, schemaJSON, kind, isToolSearch(format, client, name, typ)
}

// isToolSearch reports whether a declaration is a tool-search tool (events.md §6.5.2's own
// definition): a provider's server tool of a tool-search type, the client's own tool search, or
// the host's own (context-guru's tooldefer package adds one of two, depending on dialect:
// ClientSearchName on Chat/Responses function-shaped tools, or SearchName/SearchType, the
// Anthropic provider-hosted bm25 search, on Anthropic). It does not match a provider's unrelated
// search tool (a web search is not a tool search): only an exact type or name, never a
// substring.
func isToolSearch(format wire.Format, client agent.Client, name, typ string) bool {
	switch {
	case format == wire.FormatResponses && typ == "tool_search":
		return true
	case name == tooldeferClientSearchName:
		return true
	case name == tooldeferSearchName && typ == tooldeferSearchType:
		return true
	default:
		return client.IsToolSearch(name)
	}
}
