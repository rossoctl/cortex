//go:build include_plugin_contextguru

package all

import (
	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/components"
	cgconfig "github.com/rossoctl/context-guru/config"
	"github.com/rossoctl/cortex/core/plugins/contextguru"
)

// ContextGuruEventNames is the context-guru-sourced part of accountant/events.Names
// (accountant#150, docs/events/events.md §8): its component registry, its preset registry, and
// every operator it books, each with its host prefix (accwire.Operator) — the same prefix a real
// acct.ops[].operator carries on the wire, so Names.Operators must hold the PREFIXED form, unlike
// Components (core/accounting/metrics.go), whose matching strips it.
//
// Only this file imports context-guru, behind the SAME include_plugin_contextguru tag as
// core/plugins/contextguru itself (plugins_contextguru.go): core/accounting/eventsexport, where
// events.New is actually called, is built into every binary with no tags at all, and must not pull
// in context-guru's ~16 MiB of transitive dependencies just to assemble an allowlist. A binary
// built without this tag gets eventnames_contextguru_stub.go's empty answer instead, so the caller
// (cmd/cortex) can call this function unconditionally.
func ContextGuruEventNames() events.Names {
	componentNames := components.Names()
	outside := accwire.OperatorsOutsideRegistry()
	operators := make([]string, 0, len(componentNames)+len(outside))
	for _, name := range componentNames {
		operators = append(operators, accwire.Operator(name))
	}
	for _, name := range outside {
		if name == accwire.OpKeeper {
			// Bare "keeper" (accountant.PingOperator): core/accounting.EventNames's
			// cortexOperators already names it once, unprefixed, shared with Cortex's own
			// keep-alive spend.
			continue
		}
		operators = append(operators, accwire.Operator(name))
	}
	return events.Names{
		Operators:  operators,
		Components: componentNames,
		Presets:    cgconfig.PresetNames(),
		// The 5 cg.sweep.*/cg.defer.*/cg.ka.* enums (accountant/events §6.9.1, §6.9.3): each
		// value list is built in core/plugins/contextguru/events_facts.go, right beside the code
		// that actually produces the runtime value, so the two can never drift apart (this file
		// is the one other place, behind the same build tag, that can still name them).
		Enums: map[string][]string{
			"cg.sweep.warm_gate":              contextguru.CGSweepWarmGateValues,
			"cg.defer.client_search_disabled": contextguru.CGDeferClientSearchDisabledValues,
			"cg.defer.probe":                  contextguru.CGDeferProbeValues,
			"cg.ka.strategy":                  contextguru.CGKAStrategyValues,
			"cg.ka.skip_reason":               contextguru.CGKASkipReasonValues,
		},
	}
}
