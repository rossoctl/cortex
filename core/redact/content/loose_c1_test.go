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
	// From the review of #2425: a C1 CSI beside a 7-bit one, and a C1 string sequence to its ST or
	// BEL (OSC, DCS, SOS, PM, APC). A cleaner that drops every escape shows each key whole.
	nine := half[:9]
	for _, in := range []string{
		"ghp_" + half + "\u009b1m" + nine + "\x1b[0m" + nine,
		"ghp_" + half + "\x1b[1m" + nine + "\u009b0m" + nine,
		"ghp_" + half + "\u009d0;t\u009c" + half,
		"ghp_" + half + "\u009d0;t\x07" + half,
		"ghp_" + half + "\u009d0;t\x1b\\" + half,
		"ghp_" + half + "\u0090q\u009c" + half,
		"ghp_" + half + "\u0098x\u009c" + half,
		"ghp_" + half + "\u009ex\u009c" + half,
		"ghp_" + half + "\u009fx\u009c" + half,
	} {
		if got, _ := r.StringSkipping(in); strings.Contains(got, half[:12]) {
			t.Errorf("StringSkipping(%q) = %q, the key stays", in, got)
		}
	}
	// Text with a C1 CSI or string sequence and no key is kept.
	for _, in := range []string{"fix \u009b1mthe store\u009b0m today", "\u009b1gHello world",
		"title \u009d0;the store\u009c and \x1b[1mmore\x1b[0m", "\u0090q\u009cplain text \u009b0m"} {
		if got, _ := r.StringSkipping(in); got != in {
			t.Errorf("StringSkipping(%q) = %q, want it unchanged", in, got)
		}
	}
}
