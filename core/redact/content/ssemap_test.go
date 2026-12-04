package content

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

var testTokens = regexp.MustCompile(`\[REDACTED:[a-z_]+\]|user-[0-9a-f]{8}`)

// tokenEdits reads a mapping's result back as replacements, or says it cannot.
func TestTokenEdits(t *testing.T) {
	for _, c := range []struct {
		orig, mapped string
		ok           bool
		n            int
	}{
		{"mail alice@x.org now", "mail [REDACTED:email] now", true, 1},
		{"at end bob", "at end user-0123abcd", true, 1},
		{"/home/bob/x and /home/bob/y", "/home/user-0123abcd/x and /home/user-0123abcd/y", true, 2},
		{"github.com/alice/proj", "github.com/[REDACTED:owner]/[REDACTED:repo]", true, 2},
		// A token that was there already is no replacement.
		{"[REDACTED:api_key] and bob", "[REDACTED:api_key] and user-0123abcd", true, 1},
		// Two tokens side by side: where one ends is not known.
		{"alicebob", "[REDACTED:owner][REDACTED:repo]", false, 0},
		// A change that is not a token.
		{"hello bob", "hello robert", false, 0},
		// Two tokens far apart: the text between them may be long (from the re-check).
		{"mail alice@x.org. " + strings.Repeat("prose ", 300) + "see /home/bob/y",
			"mail [REDACTED:email]. " + strings.Repeat("prose ", 300) + "see /home/user-0123abcd/y", true, 2},
	} {
		reps, ok := tokenEdits(c.orig, c.mapped, testTokens)
		if ok != c.ok || len(reps) != c.n {
			t.Errorf("%q -> %q: ok=%v, %d edits (want %v, %d)", c.orig, c.mapped, ok, len(reps), c.ok, c.n)
		}
	}
}

// MapSSEBlocks maps a block's deltas joined, and puts each change in the delta where it starts.
func TestMapSSEBlocks_PutsAChangeWhereItStarts(t *testing.T) {
	d := func(s string) string {
		b, _ := json.Marshal(s)
		return `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":` + string(b) + "}}\n\n"
	}
	in := d("hi bo") + d("bsmith!") + "data: [DONE]\n\n"
	out := string(MapSSEBlocks([]byte(in), func(text string, _ bool) (string, func()) {
		return strings.ReplaceAll(text, "bobsmith", "user-0123abcd"), nil
	}, testTokens))
	want := d("hi user-0123abcd") + d("!") + "data: [DONE]\n\n"
	if out != want {
		t.Errorf("got\n%s\nwant\n%s", out, want)
	}
	// Unchanged: the same bytes back.
	if out := MapSSEBlocks([]byte(in), func(text string, _ bool) (string, func()) { return text, nil }, testTokens); string(out) != in {
		t.Errorf("changed: %s", out)
	}
}
