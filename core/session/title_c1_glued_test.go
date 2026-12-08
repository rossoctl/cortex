package session

import (
	"strings"
	"testing"
)

// Two title gaps left after #2185: a key with a C1 CSI inside it, and a password's name whose
// first letter is the final byte of a run's second escape ("fix ESC[0m ESC[1password: pw").
func TestSanitizeTitle_LaterEscapeGaps(t *testing.T) {
	half := strings.Repeat("G", 18)
	pw := "Hn7" + "rQx2Lp9VwKz4"
	for _, c := range []struct{ in, secret string }{
		{"ghp_" + half + "\u009b1m" + half, half[:12]},
		{"fix \x1b[0m \x1b[1password: " + pw, pw},
		{"fix \x1b[0m\x1b[1password=" + pw, pw},
		{"fix \x1b[31m \x1b[1passwd=" + pw, pw},
		// From the review of #2425: a C1 CSI beside a 7-bit one, and a C1 OSC.
		{"ghp_" + half + "\u009b1m" + half[:9] + "\x1b[0m" + half[:9], half[:12]},
		{"ghp_" + half + "\u009d0;t\u009c" + half, half[:12]},
		{"ghp_" + half + "\u009d0;t\x07" + half, half[:12]},
		// From the re-review of #2425: a C1 CSI and a zero-width space in one key.
		{"fix ghp_" + half + "\u009b1m" + half[:9] + "​" + half[:9] + " now", half[:12]},
	} {
		if got := sanitizeTitle(c.in); strings.Contains(got, c.secret) {
			t.Errorf("sanitizeTitle(%q) = %q, the secret stays", c.in, got)
		}
	}
	// A run of escapes still cannot fill the window: the text after it is shown.
	in := "fix" + strings.Repeat("\x1b[1m", 400) + " the store"
	if got := sanitizeTitle(in); !strings.Contains(got, "the store") {
		t.Errorf("sanitizeTitle(run) = %q, the text after the run is gone", got)
	}
}
