//go:build include_plugin_contextguru

package threadkind

import (
	"testing"

	"github.com/rossoctl/context-guru/cgevents"
)

// This package keeps local copies of ExtraKey, KindMain/Agent/Prefix and the ThreadKind rule, so
// it does not need to import github.com/rossoctl/context-guru/cgevents itself (the package doc
// comment says why). That only holds if the copies never drift from cgevents' own originals. This
// file builds only with include_plugin_contextguru, the one tag that already links cgevents
// (through core/plugins/all.ContextGuruEventOptions), so it can import cgevents to check that
// equality without adding the dependency back to any other profile.
func TestLocalCopiesMatchCgevents(t *testing.T) {
	if ExtraKey != cgevents.ExtraThreadKind {
		t.Errorf("ExtraKey = %q, want cgevents.ExtraThreadKind %q", ExtraKey, cgevents.ExtraThreadKind)
	}
	wantValues := []string{KindMain, KindAgent, KindPrefix}
	gotValues := cgevents.ThreadKindValues()
	if len(gotValues) != len(wantValues) {
		t.Fatalf("cgevents.ThreadKindValues() = %v, want %v", gotValues, wantValues)
	}
	for i, want := range wantValues {
		if gotValues[i] != want {
			t.Errorf("cgevents.ThreadKindValues()[%d] = %q, want %q", i, gotValues[i], want)
		}
	}
	if KindMain != cgevents.ThreadKindMain {
		t.Errorf("KindMain = %q, want cgevents.ThreadKindMain %q", KindMain, cgevents.ThreadKindMain)
	}
	if KindAgent != cgevents.ThreadKindAgent {
		t.Errorf("KindAgent = %q, want cgevents.ThreadKindAgent %q", KindAgent, cgevents.ThreadKindAgent)
	}
	if KindPrefix != cgevents.ThreadKindPrefix {
		t.Errorf("KindPrefix = %q, want cgevents.ThreadKindPrefix %q", KindPrefix, cgevents.ThreadKindPrefix)
	}
}

// ThreadKind must classify every id exactly as cgevents.ThreadKind does, for every shape that
// function's own doc comment names, plus a handful this test adds for coverage.
func TestThreadKindMatchesCgevents(t *testing.T) {
	ids := []string{"", "main", "a:sub-1", "a:", "p:abcdef0", "p:", "something-else", "A:sub-1"}
	for _, id := range ids {
		if got, want := ThreadKind(id), cgevents.ThreadKind(id); got != want {
			t.Errorf("ThreadKind(%q) = %q, want cgevents.ThreadKind's answer %q", id, got, want)
		}
	}
}
