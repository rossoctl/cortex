package session

import (
	"strings"
	"testing"
)

// From the review of #2164 (title.go:935): the squeeze counted each control rune, but the fold
// makes a run of them one space, so a run of zero-width spaces or C0 controls filled the window
// and pushed a secret past its end. A run now keeps one rune.
func TestSanitizeTitle_ControlRunsDoNotFillTheWindow(t *testing.T) {
	zw, c0 := string(rune(0x200b)), string(rune(0x01))
	pw := "S3cretPassw0rdXYZ"
	key := fakeGitHubKey()
	for name, in := range map[string]string{
		"zero-width before a URL": "fix" + strings.Repeat(zw, 415) + "https://admin:" + pw + "@db.example.com now",
		"C0 before a URL":         "fix" + strings.Repeat(c0, 1250) + "https://admin:" + pw + "@db.example.com now",
		"zero-width in a key":     "fix " + key[:8] + strings.Repeat(zw, 420) + key[8:],
		"mixed run":               "fix" + strings.Repeat(zw+c0, 400) + "https://admin:" + pw + "@db.example.com now",
	} {
		got := sanitizeTitle(in)
		if strings.Contains(got, "S3cret") || strings.Contains(got, "GGGG") || !strings.Contains(got, "[REDACTED") {
			t.Errorf("%s: %q", name, got)
		}
	}
	// Combining marks and skin-tone modifiers filling the window (the clipTitle probe of the
	// review of b038666c): this fold keeps them, so the title shows them, not the cut.
	for name, filler := range map[string]string{"mark": string(rune(0x301)), "skin tone": string(rune(0x1f3fb))} {
		n := titleRawBytes / len(filler)
		for k := n - 60; k <= n; k++ {
			if got := sanitizeTitle("x" + strings.Repeat(filler, k) + "https://admin:" + pw + "@db.example.com"); strings.Contains(got, "S3c") {
				t.Errorf("%s, %d: %q", name, k, got)
			}
		}
	}
}
