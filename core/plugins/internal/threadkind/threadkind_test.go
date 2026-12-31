package threadkind

import (
	"net/http"
	"testing"

	"github.com/rossoctl/context-guru/cgevents"
	"github.com/rossoctl/cortex/core/pipeline"
)

// No context-guru plugin ran, no subagent header: the primary thread.
func TestOf_NoAccountingThreadNoSubagent_Main(t *testing.T) {
	pctx := &pipeline.Context{}
	if got := Of(pctx); got != cgevents.ThreadKindMain {
		t.Errorf("Of() = %q, want %q", got, cgevents.ThreadKindMain)
	}
}

// core/accounting.ThreadOf's default rule named the thread from the bare subagent header
// (no "a:" prefix, context-guru#1916): Agent, not read through cgevents.ThreadKind, which would
// misclassify the bare id as a prefix thread or as "other".
func TestOf_SubagentWithNoAccountingThread_Agent(t *testing.T) {
	h := http.Header{}
	h.Set(pipeline.ClaudeCodeAgentIDHeader, "a1a2e36cb5946f31c")
	pctx := &pipeline.Context{Headers: h}
	if got := Of(pctx); got != cgevents.ThreadKindAgent {
		t.Errorf("Of() = %q, want %q", got, cgevents.ThreadKindAgent)
	}
}

// core/plugins/contextguru named the thread with a prefix-continuity id: cgevents.ThreadKind
// classifies the "p:" shape as Prefix.
func TestOf_AccountingThreadPrefixID_Prefix(t *testing.T) {
	pctx := &pipeline.Context{}
	pctx.SetAccountingThread("p:abcdef012345", "main")
	if got := Of(pctx); got != cgevents.ThreadKindPrefix {
		t.Errorf("Of() = %q, want %q", got, cgevents.ThreadKindPrefix)
	}
}

// core/plugins/contextguru's accountingThread returns "" for the primary thread (see its own
// doc comment): cgevents.ThreadKind("") is Main.
func TestOf_AccountingThreadEmptyID_Main(t *testing.T) {
	pctx := &pipeline.Context{}
	pctx.SetAccountingThread("main", "")
	if got := Of(pctx); got != cgevents.ThreadKindMain {
		t.Errorf("Of() = %q, want %q", got, cgevents.ThreadKindMain)
	}
}

// A subagent header is ALSO present, but an accounting thread was named: rule 1 (AccountingThread)
// takes precedence over rule 2 (bare Subagent), matching core/accounting.ThreadOf's own precedence.
func TestOf_AccountingThreadWinsOverSubagent(t *testing.T) {
	h := http.Header{}
	h.Set(pipeline.ClaudeCodeAgentIDHeader, "a1a2e36cb5946f31c")
	pctx := &pipeline.Context{Headers: h}
	pctx.SetAccountingThread("p:abcdef012345", "main")
	if got := Of(pctx); got != cgevents.ThreadKindPrefix {
		t.Errorf("Of() = %q, want %q (AccountingThread must win over Subagent)", got, cgevents.ThreadKindPrefix)
	}
}

// An id shape ThreadKind does not recognize (neither "", "main", "a:"-, nor "p:"-prefixed) is not
// a case core/plugins/contextguru's accountingThread ever actually returns, but Of must still not
// panic or silently default to "main": it passes ThreadKind's own "" (which the accountant's
// encoder sends as "other") straight through.
func TestOf_AccountingThreadUnknownShape_PassesThroughThreadKindsAnswer(t *testing.T) {
	pctx := &pipeline.Context{}
	pctx.SetAccountingThread("something-else", "")
	if got, want := Of(pctx), cgevents.ThreadKind("something-else"); got != want {
		t.Errorf("Of() = %q, want ThreadKind's own answer %q", got, want)
	}
}

func TestExtraValue(t *testing.T) {
	got := ExtraValue(cgevents.ThreadKindAgent)
	want := map[string]any{cgevents.ExtraThreadKind: cgevents.ThreadKindAgent}
	if len(got) != len(want) || got[cgevents.ExtraThreadKind] != want[cgevents.ExtraThreadKind] {
		t.Errorf("ExtraValue() = %+v, want %+v", got, want)
	}
}

func TestExtra_MatchesOf(t *testing.T) {
	pctx := &pipeline.Context{}
	pctx.SetAccountingThread("p:abcdef012345", "main")
	got := Extra(pctx)
	if got[cgevents.ExtraThreadKind] != Of(pctx) {
		t.Errorf("Extra() = %+v, want key %q = Of()'s answer %q", got, cgevents.ExtraThreadKind, Of(pctx))
	}
}
