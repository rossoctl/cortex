package threadkind

import (
	"net/http"
	"testing"

	"github.com/rossoctl/cortex/core/pipeline"
)

// No context-guru plugin ran, no subagent header: the primary thread.
func TestOf_NoAccountingThreadNoSubagent_Main(t *testing.T) {
	pctx := &pipeline.Context{}
	if got := Of(pctx); got != KindMain {
		t.Errorf("Of() = %q, want %q", got, KindMain)
	}
}

// core/accounting.ThreadOf's default rule named the thread from the bare subagent header
// (no "a:" prefix, context-guru#1916): Agent, not read through ThreadKind, which would
// misclassify the bare id as a prefix thread or as "other".
func TestOf_SubagentWithNoAccountingThread_Agent(t *testing.T) {
	h := http.Header{}
	h.Set(pipeline.ClaudeCodeAgentIDHeader, "a1a2e36cb5946f31c")
	pctx := &pipeline.Context{Headers: h}
	if got := Of(pctx); got != KindAgent {
		t.Errorf("Of() = %q, want %q", got, KindAgent)
	}
}

// core/plugins/contextguru named the thread with a prefix-continuity id: ThreadKind classifies
// the "p:" shape as Prefix.
func TestOf_AccountingThreadPrefixID_Prefix(t *testing.T) {
	pctx := &pipeline.Context{}
	pctx.SetAccountingThread("p:abcdef012345", "main")
	if got := Of(pctx); got != KindPrefix {
		t.Errorf("Of() = %q, want %q", got, KindPrefix)
	}
}

// core/plugins/contextguru's accountingThread returns "" for the primary thread (see its own
// doc comment): ThreadKind("") is Main.
func TestOf_AccountingThreadEmptyID_Main(t *testing.T) {
	pctx := &pipeline.Context{}
	pctx.SetAccountingThread("main", "")
	if got := Of(pctx); got != KindMain {
		t.Errorf("Of() = %q, want %q", got, KindMain)
	}
}

// A subagent header is ALSO present, but an accounting thread was named: rule 1 (AccountingThread)
// takes precedence over rule 2 (bare Subagent), matching core/accounting.ThreadOf's own precedence.
func TestOf_AccountingThreadWinsOverSubagent(t *testing.T) {
	h := http.Header{}
	h.Set(pipeline.ClaudeCodeAgentIDHeader, "a1a2e36cb5946f31c")
	pctx := &pipeline.Context{Headers: h}
	pctx.SetAccountingThread("p:abcdef012345", "main")
	if got := Of(pctx); got != KindPrefix {
		t.Errorf("Of() = %q, want %q (AccountingThread must win over Subagent)", got, KindPrefix)
	}
}

// An id shape ThreadKind does not recognize (neither "", "main", "a:"-, nor "p:"-prefixed) is not
// a case core/plugins/contextguru's accountingThread ever actually returns, but Of must still not
// panic or silently default to "main": it passes ThreadKind's own "" (which the accountant's
// encoder sends as "other") straight through.
func TestOf_AccountingThreadUnknownShape_PassesThroughThreadKindsAnswer(t *testing.T) {
	pctx := &pipeline.Context{}
	pctx.SetAccountingThread("something-else", "")
	if got, want := Of(pctx), ThreadKind("something-else"); got != want {
		t.Errorf("Of() = %q, want ThreadKind's own answer %q", got, want)
	}
}

// ThreadKind's own 4 shapes, pinned directly (Of's tests above exercise it only through pctx).
func TestThreadKind(t *testing.T) {
	cases := map[string]string{
		"":          KindMain,
		"main":      KindMain,
		"a:sub-1":   KindAgent,
		"p:abcdef0": KindPrefix,
		"something": "",
	}
	for id, want := range cases {
		if got := ThreadKind(id); got != want {
			t.Errorf("ThreadKind(%q) = %q, want %q", id, got, want)
		}
	}
}

func TestExtraValue(t *testing.T) {
	got := ExtraValue(KindAgent)
	want := map[string]any{ExtraKey: KindAgent}
	if len(got) != len(want) || got[ExtraKey] != want[ExtraKey] {
		t.Errorf("ExtraValue() = %+v, want %+v", got, want)
	}
}

func TestExtra_MatchesOf(t *testing.T) {
	pctx := &pipeline.Context{}
	pctx.SetAccountingThread("p:abcdef012345", "main")
	got := Extra(pctx)
	if got[ExtraKey] != Of(pctx) {
		t.Errorf("Extra() = %+v, want key %q = Of()'s answer %q", got, ExtraKey, Of(pctx))
	}
}
