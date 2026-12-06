package content

import (
	"strings"
	"testing"
)

// A C1 CSI (U+009B, "1m") inside a key: shown with the sequence dropped, or only its control, the
// key is whole, so StringSkipping replaces it.
func TestStringSkipping_AC1CSIInsideAKey(t *testing.T) {
	half := strings.Repeat("G", 18)
	r := New()
	for _, in := range []string{
		"ghp_" + half + "\u009b1m" + half,
		"token ghp_" + half + "\u009b31;1m" + half + " done",
		"ghp_" + half[:8] + "\u009b" + half[:8] + strings.Repeat("H", 20),
	} {
		if got, _ := r.StringSkipping(in); strings.Contains(got, half[:12]) {
			t.Errorf("StringSkipping(%q) = %q, the key stays", in, got)
		}
	}
	// Text with a C1 CSI and no key is kept.
	for _, in := range []string{"fix \u009b1mthe store\u009b0m today", "\u009b1gHello world"} {
		if got, _ := r.StringSkipping(in); got != in {
			t.Errorf("StringSkipping(%q) = %q, want it unchanged", in, got)
		}
	}
}
