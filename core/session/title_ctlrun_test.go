package session

import (
	"strings"
	"testing"
)

// A title stored by the old clip, cut at maxTitleLen inside a URL's password before its "@", is
// read back with the password replaced (a fresh title is redacted whole before its clip).
func TestRedactStoredTitle_URLPasswordCut(t *testing.T) {
	for _, url := range []string{"https://admin:S3cretPassw0rdXYZ@db.example.com", "postgres://u:S3cretPassw0rd@db:5432/x", "redis://:S3cretPassw0rd@cache:6379"} {
		for n := 40; n < maxTitleLen; n++ {
			stored := cutRunes("connect "+strings.Repeat("w", n)+" "+url+" now", maxTitleLen)
			if !strings.Contains(stored, "S3c") || strings.Contains(stored, "@") {
				continue // the old clip did not cut inside the password
			}
			if got := redactStoredTitle(stored); strings.Contains(got, "S3c") || !strings.Contains(got, "[REDACTED:password]") {
				t.Errorf("%d: %q -> %q", n, stored, got)
			}
		}
	}
}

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
