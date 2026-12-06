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
	// The same drop for rules anchored on a word other than a key prefix: the run's second
	// sequence took the "h" of the host, the "m" of mysql, the "p" of password, the "c" of curl.
	for _, text := range []string{
		"hooks.slack.com/services/T01ABCDEF/B02GHIJKL/Sunflower8Wk3Lp9Vb5Xr7",
		"mysql -uroot -pSunflower",
		"password: Sunflower",
		"curl -u bob:Sunflower https://x.io",
	} {
		for _, pre := range []string{"fix \x1b[0m\x1b", "fix \x1b(B\x1b", "\x1b[0m\x1b"} {
			if got := sanitizeTitle(pre + text); strings.Contains(got, "Sunflower") {
				t.Errorf("%q\n -> %q, still holds the secret", pre+text, got)
			}
		}
	}
	// From the bot's third review: the escape that takes the first letter followed by a zero-width
	// rune or by another escape, not by visible text. The squeeze never drops a two-byte "ESC x",
	// and the rules keep it as ESC and its letter, so "ESC g" + "ESC[1m" + "hp_" reads "ghp_".
	// From the fourth review: more than 16 bytes between them (six zero-width spaces, a truecolor
	// SGR, an OSC 8 link), which beat a bounded look-ahead.
	zw6 := strings.Repeat(string(rune(0x200b)), 6)
	truecolor := "\x1b[38;2;255;100;0m"
	for _, in := range []string{
		"fix \x1b[0m\x1bg" + zw6 + "hp_" + strings.Repeat("G", 36),
		"fix \x1b[0m\x1bp" + zw6 + "assword: Sunflower",
		"fix \x1b[0m\x1bg" + truecolor + "hp_" + strings.Repeat("G", 36),
		"fix \x1b[0m\x1bp" + truecolor + "assword: Sunflower",
		"fix \x1b[0m\x1bg\x1b]8;;https://example.com/x\x07hp_" + strings.Repeat("G", 36),
		"fix \x1b[0m\x1bg" + zw6[:3] + "\x1b[1m" + zw6[:3] + "\x1b[2m" + zw6[:3] + "hp_" + strings.Repeat("G", 36),
		"fix \x1b[0m\x1bp\u200bassword: Sunflower",
		"fix \x1b[0m\x1bg\u200bhp_" + strings.Repeat("G", 36),
		"fix \x1b[0m\x1bg\u200dhp_" + strings.Repeat("G", 36),
		"fix \x1b[0m\x1bg\x1b[1mhp_" + strings.Repeat("G", 36),
		"fix \x1b[0m\x1bg\x1b[0mhp_" + strings.Repeat("G", 36),
	} {
		if got := sanitizeTitle(in); strings.Contains(got, "Sunflower") || strings.Contains(got, "GGGGGGGG") {
			t.Errorf("%q\n -> %q, still holds the secret", in, got)
		}
	}
	// From the fifth review: the other escapes whose last byte was text before they were read as
	// sequences, a charset selection "ESC ( x" (or "ESC SP x", "ESC # x") and a C1 CSI "U+009B x",
	// with a sequence or zero-width runes before the rest of the key. Kept by the squeeze and by
	// the rules' probe alike; the last two rows have no earlier sequence, so only the probe drops them.
	c1 := string(rune(0x9b))
	for _, in := range []string{
		"fix \x1b[0m\x1b(g" + truecolor + "hp_" + strings.Repeat("G", 36),
		"fix \x1b[0m\x1b(g" + zw6 + "hp_" + strings.Repeat("G", 36),
		"fix \x1b[0m\x1b(g\x1b]8;;https://example.com/x\x07hp_" + strings.Repeat("G", 36),
		"fix \x1b[0m\x1b(p" + truecolor + "assword: Sunflower99x",
		"fix \x1b[0m\x1b g" + truecolor + "hp_" + strings.Repeat("G", 36),
		"fix \x1b[0m\x1b#g" + truecolor + "hp_" + strings.Repeat("G", 36),
		"fix \x1b[0m" + c1 + "g" + truecolor + "hp_" + strings.Repeat("G", 36),
		"fix \x1b[0m" + c1 + "g" + zw6 + "hp_" + strings.Repeat("G", 36),
		"fix \x1b[0m" + c1 + "p" + truecolor + "assword: Sunflower99x",
		"fix \x1b(g" + truecolor + "hp_" + strings.Repeat("G", 36),
		"fix " + c1 + "g" + truecolor + "hp_" + strings.Repeat("G", 36),
	} {
		if got := sanitizeTitle(in); strings.Contains(got, "Sunflower") || strings.Contains(got, "GGGGGGGG") {
			t.Errorf("%q\n -> %q, still holds the secret", in, got)
		}
	}
	// A run of sequences is still cut to its first one when no text follows the rest directly.
	if got := sanitizeTitle("fix \x1b[0m\x1b[1m\x1b[2m\x1b[3m done"); strings.Count(got, "[") != 1 {
		t.Errorf("run of sequences kept: %q", got)
	}
	testSixthReviewRows(t)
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

// From the CodeRabbit review of the cut-down change: a CSI that opens the title. Keeping the ESC
// the trim cut off made the squeeze and the probe skip "ESC[1p" whole, its "p" with it; main
// trimmed the ESC and read "[1password" as text. Both redacted on main.
func TestSanitizeTitle_ACSIThatOpensTheTitle(t *testing.T) {
	for _, in := range []string{
		"\x1b[1p" + string(rune(0x301)) + "assword=Sunflower\nHOST=db",
		"\x1b[0m\x1b[1password: Sunflower99x",
	} {
		if got := sanitizeTitle(in); strings.Contains(got, "Sunflower") {
			t.Errorf("%q\n -> %q, still holds the password", in, got)
		}
	}
	// From the review of that fix: a title that opens with an SGR glued to a key (leak 1 at the
	// title's start, the commonest shape of a colored key), with or without blanks before it,
	// is read with the ESC put back too.
	key := fakeGitHubKey()
	for _, in := range []string{
		"\x1b[31m" + key,
		"\x1b[0mtoken" + key,
		"  \x1b[1;31m" + key,
		"\t\x1b[38;2;10;20;30m" + key,
	} {
		if got := sanitizeTitle(in); strings.Contains(got, "GGGGGGGG") {
			t.Errorf("%q\n -> %q, still holds the key", in, got)
		}
	}
	// The escapes the trim must still keep: a DCS whose leftover is glued to a key.
	if got := sanitizeTitle("\x1bP1ghp_" + strings.Repeat("G", 36) + "\x1b\\"); strings.Contains(got, "GGGGGGGG") {
		t.Errorf("a DCS that opens the title: %q", got)
	}
}

// testSixthReviewRows are the sixth review's inputs, all redacted on main.
//   - A run's first sequence a CSI whose final byte is the word's first letter, then an SGR or an
//     OSC 8: main's fold dropped the second sequence and showed the letter glued to the word.
//   - A C1 CSI with parameters ("U+009B 1 p"): main read every byte after U+009B as text.
func testSixthReviewRows(t *testing.T) {
	t.Helper()
	c1 := string(rune(0x9b))
	zw6 := strings.Repeat(string(rune(0x200b)), 6)
	truecolor := "\x1b[38;2;255;100;0m"
	for _, in := range []string{
		"fix \x1b[1p\x1b[31massword: Sunflower99x",
		"fix \x1b[1p\x1b[0massword: Sunflower99x",
		"fix \x1b[1p" + truecolor + "assword: Sunflower99x",
		"fix \x1b[1p\x1b]8;;https://example.com/x\x07assword: Sunflower99x",
		"fix \x1b[1p\x1b[31mASSWORD=Sunflower99x",
		"fix " + c1 + "1p" + truecolor + "assword: Sunflower99x",
		"fix " + c1 + "0;1p" + truecolor + "assword: Sunflower99x",
		"fix " + c1 + "1 p" + truecolor + "assword: Sunflower99x",
		"fix " + c1 + "1 g" + truecolor + "hp_" + strings.Repeat("G", 36),
		"fix \x1b[0m" + c1 + "1p" + truecolor + "assword: Sunflower99x",
		"fix \x1b[0m" + c1 + "1p" + zw6 + "assword: Sunflower99x",
	} {
		if got := sanitizeTitle(in); strings.Contains(got, "Sunflower") || strings.Contains(got, "GGGGGGGG") {
			t.Errorf("%q\n -> %q, still holds the secret", in, got)
		}
	}
}
