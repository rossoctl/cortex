package claude

import (
	"strings"
	"testing"
)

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
	// Not cut: the title keeps its last word.
	if got := clipTitle(block + "fix the login page"); got != "fix the login page" {
		t.Errorf("uncut title: %q", got)
	}
}
