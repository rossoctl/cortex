// Package threadkind gives the x.thread_kind host extra (cgevents.ThreadKind,
// docs/events/events.md §6.12, context-guru#1916) for a request's thread, from the SAME facts
// core/accounting.ThreadOf reads.
//
// The 3 call sites that emit an accountant.request/call/ping event each need this: inferenceparser's
// emitRequestEvent (events.Request), core/plugins/contextguru's callbooking.go (events.Call) and
// ping.go (events.Ping). They are two different plugin packages, so the one rule below lives here
// rather than being copied into each.
package threadkind

import (
	"github.com/rossoctl/context-guru/cgevents"
	"github.com/rossoctl/cortex/core/pipeline"
)

// Of classifies pctx's thread into one of cgevents' 3 ExtraThreadKind values (main, agent or
// prefix). It never returns "" for a Cortex request: the 3 cases below cover every shape
// core/accounting.ThreadOf itself can produce.
//
// cgevents.ThreadKind(id) classifies a RAW id this engine's own thread package produced ("a:" for
// an agent-named thread, "p:" for a prefix-continuity one). Cortex's own subagent id
// (pctx.Subagent()) is NOT that shape: it is the bare X-Claude-Code-Agent-Id header value, with no
// "a:" prefix (context-guru#1916's research comment on cortex#...). So this function does not call
// cgevents.ThreadKind on pctx.Subagent() directly, which would read it as a thread.IsAgentThread
// false and give the wrong answer (or, worse, an accidental match against a real "p:" id). It
// reasons from the facts pctx already holds instead:
//
//  1. core/plugins/contextguru named the thread (pctx.AccountingThread() ok): that id IS one of
//     context-guru's own shapes (accountingThread's own doc comment in
//     core/plugins/contextguru/thread.go never hands back an "a:" id — only "" for the primary
//     thread, by way of core/accounting.ThreadOf's own "main" default, or the engine's own "p:"
//     prefix id), so cgevents.ThreadKind(id) applies.
//  2. Otherwise, pctx.Subagent() != "": core/accounting.ThreadOf's own default rule named the
//     thread from the bare subagent header. Agent.
//  3. Otherwise: the primary thread. Main.
func Of(pctx *pipeline.Context) string {
	if id, _, ok := pctx.AccountingThread(); ok {
		return cgevents.ThreadKind(id)
	}
	if pctx.Subagent() != "" {
		return cgevents.ThreadKindAgent
	}
	return cgevents.ThreadKindMain
}

// Extra builds the single-key Extra map (cgevents.ExtraThreadKind) a Cortex emit call site sets on
// an event it has already built, from pctx. Mirrors cgevents.ThreadKindExtraValue's shape, for the
// 3 Cortex call sites that cannot call that function directly (pctx.Subagent()'s id is not the
// shape ThreadKind(id) expects; see Of's own doc comment).
func Extra(pctx *pipeline.Context) map[string]any {
	return ExtraValue(Of(pctx))
}

// ExtraValue builds the single-key Extra map from kind, a value Of already gave. For a call site
// that must read pctx eagerly, on the request goroutine, and close over the result from another
// goroutine (core/plugins/contextguru/callbooking.go's callRecordHook hook, ping.go's
// pingEmitter.KeepAlivePing, which runs with no live pctx at all): Of itself is never safe to call
// there, but the string kind it already gave is.
func ExtraValue(kind string) map[string]any {
	return map[string]any{cgevents.ExtraThreadKind: kind}
}
