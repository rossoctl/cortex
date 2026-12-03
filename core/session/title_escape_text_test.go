package session

import (
	"strings"
	"testing"
)

// The fold shows what an escape sequence holds besides its ESC (and an OSC's BEL): "[31m", or an
// OSC's text. So the rules must read that text as the fold shows it, not only with the sequence
// left out.
func TestSanitizeTitle_TextAnEscapeShows(t *testing.T) {
	key := fakeGitHubKey()
	for _, in := range []string{
		// A key glued to a word, an escape between: with the escape left out there is no word
		// boundary before the key, and the fold shows "[31m" glued to it.
		"token\x1b[31m" + key,
		"token\x1b[31m" + key + "\x1b[0m done",
		"fix\x1b[1;31m" + key,
		// From the hostile review: a CSI inside an OSC, other escape kinds whose leftover the
		// fold shows glued to the key, and a CSI longer than 64 bytes.
		"fix \x1b]0;token\x1b[31m" + key + "\a",
		"token\x1b(B" + key,
		"token\x1b[m\x1b(B" + key,
		"token\x1b7" + key,
		"token\u009b31m" + key,
		"\x1bP1" + key + "\x1b\\",
		"\x1b_x" + key,
		"token\x1b[1" + key,
		"token\x1b[" + strings.Repeat("0;", 32) + "31m" + key,
		"token\x1b" + key,
		// From the bot review: an escape before ESC + the key's first letter. The squeeze kept
		// only a run's first sequence, so it dropped "ESC g" with the key's "g".
		"fix \x1b[0m\x1b" + key,
		"\x1b[0m\x1b" + key,
		"fix \x1b(B\x1b" + key,
		"fix \x1b7\x1b" + key,
		"fix \x1b[0m\x1b[1" + key,
		"fix \x1b[31m\x1b[1;2" + key,
	} {
		if got := sanitizeTitle(in); strings.Contains(got, "GGGGGGGG") {
			t.Errorf("%q\n -> %q, still holds the key", in, got)
		}
	}
	for _, in := range []string{
		// An OSC's text is shown by the fold; with the OSC left out the rules never read it, and
		// after the fold its line break is a space and the password reads as prose.
		"fix \x1b]0;DB_PASSWORD=Sunflower\nDB_HOST=db\x07 done",
		"fix \x1b]0;DB_PASSWORD=Sunflower\nDB_HOST=db\x1b\\ done",
		"\x1b]2;login:\nDB_PASSWORD=Sunflower\nDB_HOST=db\x07",
		"fix \x1b]0;DB_PASSWORD\x1b[0m=Sunflower\nDB_HOST=db\a",
		"fix \u009d0;DB_PASSWORD=Sunflower\nDB_HOST=db\u009c done",
	} {
		if got := sanitizeTitle(in); strings.Contains(got, "Sunflower") {
			t.Errorf("%q\n -> %q, still holds the password", in, got)
		}
	}
	// Escapes around plain words are shown as before, and nothing is redacted.
	for in, want := range map[string]string{
		"fix \x1b[1mbold\x1b[0m text":       "fix [1mbold [0m text",
		"\x1b]0;my title\x07 fix the store": "]0;my title fix the store",
	} {
		if got := sanitizeTitle(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}
