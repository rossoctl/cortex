package accounting

import events "github.com/rossoctl/accountant/events"

// EventNames is Cortex's own contribution to accountant/events.Names (accountant#150,
// docs/events/events.md §8): every name THIS package and the plugins it does not import can be
// named without crossing the core/plugins boundary (Components' comment above says why
// core/accounting may not import core/plugins or context-guru). The caller — cmd/cortex, which can
// see every plugin and, behind its own build tag, context-guru itself — adds
// core/plugins/all.ContextGuruEventNames() (Operators, Components, Presets) and
// core/sessionexport.AllBuiltinToolNames() (BuiltinTools) to what this returns.
//
// Before this, eventsexport.Start called events.New with no events.WithNames option at all, so
// Names{} was the zero value and EVERY host name — every operator, every component, every plugin —
// left as "other" (E1): a real downloaded event showed acct.ops[].operator "other" for every op,
// despite context-guru's own components having clearly run.
func EventNames() events.Names {
	return events.Names{
		// cortexOperators: see its own comment.
		Operators: append([]string(nil), cortexOperators...),
		// cortexPlugins: see its own comment.
		Plugins: append([]string(nil), cortexPlugins...),
		// cache.host_miss_reason (docs/events/events.md §6.8): "the host's label for a cache
		// miss" is exactly missCause's own four labels, already Cortex's one place that decides
		// it (the llm.cache.misses `cause` label, shared with context-guru's missCause spec).
		Enums: map[string][]string{
			"cache.host_miss_reason": {MissColdStart, MissTTLExpiry, MissModelChanged, MissOther},
		},
	}
}

// cortexOperators are the FULL accountant.Operation.Operator / PricedOp.Operator strings Cortex
// itself books, not the bare labels Components (the `component` metric label, which strips a host
// prefix itself) uses: host.go's setting op is "cortex.model", never "model".
//
//   - "cortex.model": host.go's cortex.model, the one setting op Host.observeModelChange books
//     when no plugin's own change already claimed it.
//   - "tool-prune": its own plugin name, and the Operator its rewrite ops carry.
//   - KeeperOperator ("keeper"): the keep-alive ping's spend, accountant.PingOperator's own value
//     — context-guru's pings book the same bare name (accwire.OpKeeper), so core/plugins/all's
//     context-guru operators must not also prefix it (see ContextGuruEventNames's comment).
//   - "context-guru": the contextguru plugin's own pluginName, and the Operator of a context-guru
//     model call this host attributes to the plugin itself rather than one of its components.
//
// Leaving a name out here costs that operator "other" on every event; naming one Cortex never
// actually books costs nothing, since nothing ever sends it (Names is an allowlist, not a
// contract that every name fires).
var cortexOperators = []string{"cortex.model", "tool-prune", KeeperOperator, "context-guru"}

// cortexPlugins are every plugin's RegisterPlugin name (core/plugins/*/plugin.go's
// plugins.RegisterPlugin calls). core/accounting cannot import core/plugins (an import cycle:
// core/plugins imports core/accounting, for AccountingConsumer/EventsConsumer), so this is
// hand-maintained, the same pattern Components already uses for context-guru's registry. A plugin
// this build's tags exclude costs nothing to name (see cortexOperators's comment); a plugin added
// here with the wrong RegisterPlugin string just never matches, same as naming none at all.
var cortexPlugins = []string{
	"a2a-parser", "context-guru", "cpex", "evolve", "ibac", "inference-parser",
	"inference-router", "lineage-telemetry", "jwt-validation", "litellm-budget-track",
	"session-budget", "sparc", "static-inject", "token-broker", "token-exchange",
	"mcp-parser", "opa", "token-exchange-aiac", "script",
}
