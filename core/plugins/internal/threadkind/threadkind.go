// Package threadkind gives the x.thread_kind host extra (docs/events/events.md §6.12,
// context-guru#1916) for a request's thread, from the SAME facts core/accounting.ThreadOf reads.
//
// The 3 call sites that emit an accountant.request/call/ping event each need this: inferenceparser's
// emitRequestEvent (events.Request), core/plugins/contextguru's callbooking.go (events.Call) and
// ping.go (events.Ping). They are two different plugin packages, so the one rule below lives here
// rather than being copied into each.
//
// This package deliberately imports github.com/rossoctl/context-guru/thread, never
// github.com/rossoctl/context-guru/cgevents: inferenceparser (which this package's Of/Extra serve)
// links into every plugin profile that has include_plugin_inferenceparser, including envoy and
// cpex, neither of which links the context-guru engine at all. cgevents pulls in that engine's
// whole non-Go-stdlib closure (components/offload, tooldefer: tree-sitter, modernc.org/sqlite,
// ~8 MiB of binary size) for a single classifier function; thread has none of that (cortex#2666
// review). ExtraKey and the 3 Kind* values below are local copies of cgevents.ExtraThreadKind and
// cgevents.ThreadKind{Main,Agent,Prefix}; threadkind_contextguru_test.go, built only with
// include_plugin_contextguru (where cgevents is already linked, through
// core/plugins/all.ContextGuruEventOptions), pins them against cgevents' own copies so they
// cannot drift. The extra itself is still declared with cgevents.ThreadKindExtra()
// (core/plugins/all.ContextGuruEventOptions, tag-gated the same way), so the key, the 3 allowed
// values and the types are still dictated from exactly one place for the whole host.
package threadkind

import (
	"github.com/rossoctl/context-guru/thread"
	"github.com/rossoctl/cortex/core/pipeline"
)

// ExtraKey is the host extra key (cgevents.ExtraThreadKind). See the package doc for why this is
// a local copy.
const ExtraKey = "thread_kind"

// KindMain, KindAgent and KindPrefix are the 3 values ExtraKey carries (cgevents.ThreadKindMain,
// .ThreadKindAgent, .ThreadKindPrefix). See the package doc for why these are local copies.
const (
	KindMain   = "main"
	KindAgent  = "agent"
	KindPrefix = "prefix"
)

// ThreadKind classifies id, a RAW thread id context-guru's own thread package produced
// (thread.Resolve's Result.ID: thread.Primary, a thread.IsAgentThread id, or a
// thread.IsPrefixThread id), into one of the 3 ExtraKey values. This is a local copy of
// cgevents.ThreadKind's exact rule (package doc); threadkind_contextguru_test.go pins them equal.
//
// ThreadKind returns "" for a shape it does not recognize. "" is not a value the accountant's
// events.WithExtra(ExtraKey, ...) declares (core/plugins/all.ContextGuruEventOptions), so the
// module's own encoder sends it as "other" on the wire — never "main" by default, which would
// misreport an unknown thread as the primary one.
//
// A host whose thread ids are not one of these 3 shapes cannot classify its own thread from the
// id string alone and must not call this function for that purpose: Cortex's own bare subagent id
// (pctx.Subagent(), the raw X-Claude-Code-Agent-Id header value, with no "a:" prefix) is such an
// id. Of, below, never passes it to ThreadKind.
func ThreadKind(id string) string {
	switch {
	case id == "" || id == "main":
		return KindMain
	case thread.IsAgentThread(id):
		return KindAgent
	case thread.IsPrefixThread(id):
		return KindPrefix
	default:
		return ""
	}
}

// Of classifies pctx's thread into one of the 3 ExtraKey values. It never returns "" for a Cortex
// request: the 3 cases below cover every shape core/accounting.ThreadOf itself can produce.
//
// ThreadKind(id) classifies a RAW id context-guru's own thread package produced ("a:" for an
// agent-named thread, "p:" for a prefix-continuity one). Cortex's own subagent id
// (pctx.Subagent()) is NOT that shape: it is the bare X-Claude-Code-Agent-Id header value, with no
// "a:" prefix (context-guru#1916's research comment on cortex#2666). So this function does not
// call ThreadKind on pctx.Subagent() directly, which would read it as a thread.IsAgentThread false
// and give the wrong answer (or, worse, an accidental match against a real "p:" id). It reasons
// from the facts pctx already holds instead:
//
//  1. core/plugins/contextguru named the thread (pctx.AccountingThread() ok): that id IS one of
//     context-guru's own shapes (accountingThread's own doc comment in
//     core/plugins/contextguru/thread.go never hands back an "a:" id — only "" for the primary
//     thread, by way of core/accounting.ThreadOf's own "main" default, or the engine's own "p:"
//     prefix id), so ThreadKind(id) applies.
//  2. Otherwise, pctx.Subagent() != "": core/accounting.ThreadOf's own default rule named the
//     thread from the bare subagent header. Agent.
//  3. Otherwise: the primary thread. Main.
//
// Of serves only core/plugins/inferenceparser's request event, where pctx is live and this
// request's OWN thread (not a model call's, or a keep-alive ping's) is exactly what the event's
// Thread.ID already is. core/plugins/contextguru's call and ping events classify from their own
// call's/ping's raw engine thread id instead (callbooking.go, ping.go): pctx's accounting thread
// can differ from a call's or a ping's own thread (cortex#2666 review, callbooking.go:131's own
// doc comment on PR #2617).
func Of(pctx *pipeline.Context) string {
	if id, _, ok := pctx.AccountingThread(); ok {
		return ThreadKind(id)
	}
	if pctx.Subagent() != "" {
		return KindAgent
	}
	return KindMain
}

// Extra builds the single-key Extra map (ExtraKey) a Cortex emit call site sets on an event it has
// already built, from pctx. See Of's own doc comment for which call sites use this.
func Extra(pctx *pipeline.Context) map[string]any {
	return ExtraValue(Of(pctx))
}

// ExtraValue builds the single-key Extra map from kind, a value ThreadKind or Of already gave.
func ExtraValue(kind string) map[string]any {
	return map[string]any{ExtraKey: kind}
}
