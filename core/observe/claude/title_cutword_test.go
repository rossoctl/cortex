package claude

import (
	"strings"
	"testing"
)

// From the review of #2164 (scrub.go:270): a key glued to a word by a dropped rune and split by a
// combining mark, which the squeeze keeps, came back whole: the probes that restore its boundary
// read it split. They skip what StringSkipping skips.
func TestClipTitle_KeySplitByACombiningMarkAndGlued(t *testing.T) {
	key := fakeKey()
	acute, zw := string(rune(0x301)), string(rune(0x200b))
	for name, in := range map[string]string{
		"nul, mark":         "fix\x00" + key[:10] + acute + key[10:],
		"form feed, mark":   "fix\f" + key[:10] + acute + key[10:],
		"nul, two marks":    "fix\x00" + key[:6] + acute + key[6:12] + acute + key[12:],
		"nul, mark and zws": "fix\x00" + key[:10] + acute + zw + key[10:],
	} {
		if got := clipTitle(in); strings.Contains(got, "GGGG") || strings.Contains(got, key[:4]) {
			t.Errorf("%s: %q", name, got)
		}
	}
}

// A title stored by the old clip, cut at MaxTitleLen inside a URL's password before its "@" (a
// DB URL pasted into the first prompt), is shown with the password replaced. A fresh title is
// redacted whole before its clip; this is the title harvested before the rules applied.
func TestRedactStoredTitles_URLPasswordCut(t *testing.T) {
	for _, url := range []string{"https://admin:S3cretPassw0rdXYZ@db.example.com", "postgres://u:S3cretPassw0rd@db:5432/x", "redis://:S3cretPassw0rd@cache:6379"} {
		for n := 40; n < MaxTitleLen; n++ {
			stored := string([]rune("connect " + strings.Repeat("w", n) + " " + url + " now")[:MaxTitleLen])
			if !strings.Contains(stored, "S3c") || strings.Contains(stored, "@") {
				continue // the old clip did not cut inside the password
			}
			m := map[string]SessionMetadata{"s": {Title: stored}}
			RedactStoredTitles(m)
			if got := m["s"].Title; strings.Contains(got, "S3c") || !strings.Contains(got, "[REDACTED:password]") {
				t.Errorf("%d: %q -> %q", n, stored, got)
			}
		}
	}
	// A host's port is no password.
	stored := string([]rune("see http://example.com:8080 " + strings.Repeat("and more words ", 6))[:MaxTitleLen-50])
	stored += strings.Repeat("x", MaxTitleLen-len([]rune(stored))-len(" http://example.com:8080")) + " http://example.com:8080"
	m := map[string]SessionMetadata{"s": {Title: stored}}
	RedactStoredTitles(m)
	if got := m["s"].Title; got != stored {
		t.Errorf("port: %q -> %q", stored, got)
	}
}

// From the light re-check of 624c08b0: a port at the clip is kept, and when the text before an
// end marker is shortened, no piece of a word is glued to the marker ("w w ... w o[REDACTED…").
func TestRedactStoredTitles_MarkerStandsAlone(t *testing.T) {
	lead := strings.Repeat("w ", 30)
	clip := func(s string) string { return string([]rune(s)[:MaxTitleLen]) }
	m := map[string]SessionMetadata{"s": {Title: clip(lead + "open redis://redis:6379 now")}}
	RedactStoredTitles(m)
	if got := m["s"].Title; strings.Contains(got, "REDACTED") {
		t.Errorf("a port: %q", got)
	}
	for n := 0; n < 20; n++ {
		stored := clip(strings.Repeat("w ", 25) + strings.Repeat("x", n) + " open https://admin:S3cretPassw0rdXYZ@db now")
		if !strings.Contains(stored, "S3c") || strings.Contains(stored, "@") {
			continue
		}
		m := map[string]SessionMetadata{"s": {Title: stored}}
		RedactStoredTitles(m)
		got := m["s"].Title
		j := strings.Index(got, "[REDACTED")
		if strings.Contains(got, "S3c") || j < 1 || got[j-1] != ' ' && got[j-1] != ':' || len([]rune(got)) > MaxTitleLen {
			t.Errorf("%d: %q -> %q", n, stored, got)
		}
	}
}

// From the review of #2164 (scrub.go:275): where the 64 KiB window cut, only a known key prefix
// or a name=value was replaced, so a URL's password or a bearer token cut short stayed. Markup
// that fills the window and is stripped later puts the cut inside the title. The word the cut
// leaves at the end is dropped.
func TestClipTitle_CutWordAtTheWindow(t *testing.T) {
	block := "<system-reminder>a note for the model</system-reminder>\n"
	leaks := 0
	for name, tail := range map[string]string{
		"url":    strings.Repeat("x", 20) + " connect to https://admin:S3cretPassw0rdXYZ@db.example.com now",
		"bearer": strings.Repeat("x", 20) + " auth Bearer zQ9zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz now",
	} {
		// Markup of every length that puts the window's end inside the tail, from its first
		// word to past its end.
		base := strings.Repeat(block, (titleRawBytes-len(tail))/len(block)-2)
		for k := 0; k <= 2*len(block)+len(tail); k++ {
			head := base + "<system-reminder>" + strings.Repeat("a", k) + "</system-reminder>\n"
			got := clipTitle(head + tail)
			if strings.Contains(got, "S3c") || strings.Contains(got, "zQ9") {
				t.Errorf("%s, %d: %q", name, k, got)
				leaks++
			}
		}
	}
	if leaks > 0 {
		t.Logf("%d leaks", leaks)
	}
	// From the hostile review of b038666c: runes that normalizing removes (combining marks,
	// skin-tone modifiers) fill the window with no word break, so the one word kept is the cut.
	url := "https://admin:S3cretPassw0rdXYZ@db.example.com"
	for name, filler := range map[string]string{"mark": string(rune(0x301)), "skin tone": string(rune(0x1f3fb))} {
		n := titleRawBytes / len(filler)
		for k := n - 60; k <= n; k++ {
			if got := clipTitle("x" + strings.Repeat(filler, k) + url); strings.Contains(got, "S3c") {
				t.Errorf("%s, %d: %q", name, k, got)
				leaks++
			}
		}
	}
	// Not cut: the title keeps its last word.
	if got := clipTitle(block + "fix the login page"); got != "fix the login page" {
		t.Errorf("uncut title: %q", got)
	}
}
