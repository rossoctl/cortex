package content

import (
	"encoding/json"
	"strings"
	"testing"
)

// A C1 CSI (U+009B, "1m") inside a key: shown with the sequence dropped, or only its control, the
// key is whole, so StringSkipping replaces it.
func TestStringSkipping_AC1CSIInsideAKey(t *testing.T) {
	half := strings.Repeat("G", 18)
	r := New()
	tail := strings.Repeat("H", 20)
	for _, c := range []struct{ in, secret string }{
		{"ghp_" + half + "\u009b1m" + half, half[:12]},
		{"token ghp_" + half + "\u009b31;1m" + half + " done", half[:12]},
		// A bare control before a letter: the whole read takes the letter for the CSI's final
		// byte, so only the control-only read sees this key (from the review of #2425: the check
		// looked for 12 G's, which this key never had).
		{"ghp_" + half[:8] + "\u009b" + half[:8] + tail, tail},
	} {
		if got, _ := r.StringSkipping(c.in); strings.Contains(got, c.secret) {
			t.Errorf("StringSkipping(%q) = %q, the key stays", c.in, got)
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
	// From the re-review of #2425: a key split by a C1 escape and also by a format character or
	// a combining mark. A cleaner that drops invisible characters shows each whole.
	for _, in := range []string{
		"ghp_" + half + "\u009b1m" + nine + "​" + nine,
		"ghp_" + half + "\u009b1m" + nine + "­" + nine,
		"ghp_" + half + "\u009b1m" + nine + "́" + nine,
		"ghp_" + half + "\u009d0;t\u009c" + nine + "​" + nine,
	} {
		if got, _ := r.StringSkipping(in); strings.Contains(got, half[:12]) {
			t.Errorf("StringSkipping(%q) = %q, the key stays", in, got)
		}
	}
	// Text with a C1 CSI or string sequence and no key is kept.
	for _, in := range []string{"fix \u009b1mthe store\u009b0m today", "\u009b1gHello world",
		"fix \u009b1mcafé to​day", "\u009b1msoft­hyphen\u009b0m",
		"title \u009d0;the store\u009c and \x1b[1mmore\x1b[0m", "\u0090q\u009cplain text \u009b0m"} {
		if got, _ := r.StringSkipping(in); got != in {
			t.Errorf("StringSkipping(%q) = %q, want it unchanged", in, got)
		}
	}
}

// From the review of #2425: a bare JSON value under a password's name split by an escape, C1
// or 7-bit, is replaced by a quoted marker, so the JSON stays valid. The reads without the
// escapes kept the edit's place but not its Quote. (A raw ESC is no valid JSON itself, so that
// case checks the quotes; the C1 one, which JSON allows, checks the whole document.)
func TestStringSkipping_ABareJSONValueStaysQuoted(t *testing.T) {
	r := New()
	for _, esc := range []string{"\u009b1m", "\x1b[1m"} {
		in := `{"pass` + esc + `word":4839172650184729}`
		got, _ := r.StringSkipping(in)
		if strings.Contains(got, "4839172650184729") || !strings.HasSuffix(got, `":"[REDACTED:password]"}`) {
			t.Errorf("StringSkipping(%q) = %q, want the value replaced by a quoted marker", in, got)
		}
		if esc[0] != 0x1b && !json.Valid([]byte(got)) {
			t.Errorf("StringSkipping(%q) = %q, not valid JSON", in, got)
		}
	}
}
