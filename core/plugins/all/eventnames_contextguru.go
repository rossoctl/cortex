//go:build include_plugin_contextguru

package all

import (
	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/cgevents"
	"github.com/rossoctl/cortex/core/accounting"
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
//
// cgevents.Names() (github.com/rossoctl/context-guru/cgevents/names.go) is the shared
// implementation context-guru's own proxy host now uses too. Its Operators list adds the bare
// "keeper" (accountant.PingOperator, with no host prefix) directly, because that proxy has no
// second place that names it. Cortex does: core/accounting.EventNames's own cortexOperators
// already lists accounting.KeeperOperator unprefixed, for Cortex's own keep-alive spend, which is
// booked the same way whether or not this build tag is on. Calling cgevents.Names() unfiltered
// here would therefore double list "keeper" in buildEventNames' merged Operators (cmd/cortex/
// accounting.go). stripKeeperOperator removes cgevents.Names()' own copy, leaving
// core/accounting's as the one place that names it — the same split the previous, hand-written
// version of this function kept.
func ContextGuruEventNames() events.Names {
	names := cgevents.Names()
	names.Operators = stripKeeperOperator(names.Operators)
	return names
}

// ContextGuruEventOptions are the events.Option values that need github.com/rossoctl/context-guru
// itself, for the SAME reason as ContextGuruEventNames above: core/accounting/eventsexport, where
// events.New is actually called, may not import context-guru (that package's own doc comment).
//
// cgevents.ThreadKindExtra() (context-guru#1916) declares the x.thread_kind host extra
// (docs/events/events.md §6.12): both hosts that emit cgevents' cg.* facts call this exact
// function, so the extra's key and type have one home and cannot drift between context-guru's own
// proxy and Cortex. See core/plugins/internal/threadkind for how Cortex SETS the extra's value on
// each event -- Cortex's own 3 call sites cannot call cgevents.ThreadKind directly, because a
// Cortex subagent id is not the shape that function expects.
func ContextGuruEventOptions() []events.Option {
	return []events.Option{cgevents.ThreadKindExtra()}
}

// stripKeeperOperator drops accounting.KeeperOperator ("keeper") from ops, in place order
// preserved, leaving every other operator (including a host-prefixed one that merely contains
// "keeper" as a substring) untouched.
func stripKeeperOperator(ops []string) []string {
	out := make([]string, 0, len(ops))
	for _, op := range ops {
		if op == accounting.KeeperOperator {
			continue
		}
		out = append(out, op)
	}
	return out
}
