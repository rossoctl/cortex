package inferenceparser

import (
	"testing"

	"github.com/rossoctl/context-guru/tooldefer"
)

// TestToolDeferConstantsMatchContextGuru pins the one thing tooldecl.go's own comment says nothing
// enforces mechanically: tooldeferClientSearchName/tooldeferSearchName/tooldeferSearchType are
// hand-copied from context-guru's tooldefer package, not imported, so that this package -- and
// every profile that links it without context-guru's engine (envoy, cpex) -- does not pull in
// tooldefer's own dependency closure (modernc.org/sqlite and the rest) for three string literals.
// A test file importing tooldefer does not change any profile's build closure (test imports are
// never linked into a binary, and this module's own go.mod/go.sum already carry tooldefer's
// closure for the include_plugin_contextguru build), so this is a real, zero-cost drift check: it
// fails the next time context-guru bumps and renames or changes one of these three values, instead
// of silently mismatching tools.decl_known at runtime.
func TestToolDeferConstantsMatchContextGuru(t *testing.T) {
	cases := []struct {
		name string
		got  string
		want string
	}{
		{"tooldeferClientSearchName", tooldeferClientSearchName, tooldefer.ClientSearchName},
		{"tooldeferSearchName", tooldeferSearchName, tooldefer.SearchName},
		{"tooldeferSearchType", tooldeferSearchType, tooldefer.SearchType},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s = %q, want %q (context-guru/tooldefer has moved on; update tooldecl.go's hand-copied constant)", c.name, c.got, c.want)
		}
	}
}
