package contentexport

import (
	"strings"
	"testing"
)

// From the reviews of b6f3a3d87: what a label check missed, each with a case that must still not
// match.
func TestLabels_ReviewMisses(t *testing.T) {
	l, err := newLabeler("", LabelConfig{
		Markers: []string{"Example Confidential"},
		Clients: []string{"Globex", "Zoë Works", "AT&T", "Procter & Gamble", "Acme", "Acme Inc"},
	})
	if err != nil {
		t.Fatal(err)
	}
	anthropic := func(s string) string {
		return `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"` + s + `"}}` + "\n\n"
	}
	openai := func(choice, s string) string {
		return `data: {"choices":[{"index":` + choice + `,"delta":{"content":"` + s + `"}}]}` + "\n\n"
	}
	tool := func(s string) string {
		return `data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"` + s + `"}}` + "\n\n"
	}
	for _, c := range []struct {
		name   string
		body   string
		stream bool
		want   string // the label, or "" for none
	}{
		// An escape Go's JSON writer uses for "&" (clawgenti).
		{"amp escaped", "{\"content\":\"AT\\u0026T report\"}", false, LabelClient},
		{"amp escaped, spaced", "{\"content\":\"Procter \\u0026 Gamble\"}", false, LabelClient},
		// A zero-width space and an accented capital written as escapes (CodeRabbit).
		{"zero-width escaped", "{\"content\":\"Example Confi\\u200bdential\"}", false, LabelMarker},
		{"capital escaped", "{\"content\":\"Zo\\u00cb Works\"}", false, LabelClient},
		{"escaped in a tool's arguments", tool(`{\"q\":\"Example Confi\\u200b`) + tool(`dential\"}`), true, LabelMarker},
		// Interleaved choices are joined each on its own (CodeRabbit).
		{"interleaved choices", openai("0", "Glo") + openai("1", "X") + openai("0", "bex"), true, LabelClient},
		{"two choices are no one word", openai("0", "Glo") + openai("1", "bex"), true, ""},
		// A byte-order mark before the first event (CodeRabbit).
		{"bom", "\xef\xbb\xbf" + anthropic("Glo") + anthropic("bex"), true, LabelClient},
		// A shorter listed name inside a longer one that fails its boundary (CodeRabbit).
		{"shorter alternative", `{"content":"Acme Incorporated"}`, false, LabelClient},
		{"no word", `{"content":"Acmeville"}`, false, ""},
	} {
		got := map[string]bool{}
		l.content([]byte(c.body), c.stream, got)
		if c.want == "" && len(got) > 0 || c.want != "" && !got[c.want] {
			t.Errorf("%s: %q -> %v, want %q", c.name, c.body, got, c.want)
		}
	}
	// The matcher alone: the raw escaped form, and the longest-then-shorter rule.
	m := newPhraseMatcher([]string{"AT&T", "Acme", "Acme Inc"}, "test")
	for s, want := range map[string]bool{
		"AT\\u0026T":        true,
		"AT\\u0026amp;T":    false,
		"Acme Incorporated": true,
		"Acme Inc.":         true,
		"AcmeInc":           false,
	} {
		if got := m.has(s); got != want {
			t.Errorf("has(%q) = %v, want %v", s, got, want)
		}
	}
	// The terms list (redaction) takes the escaped "&" too.
	tm := newTermMatcher([]string{"AT&T"}, func(string) {})
	if got := tm.replace("{\"q\":\"AT\\u0026T\"}", map[string]int{}); !strings.Contains(got, "[REDACTED:term]") {
		t.Errorf("terms: %q kept AT\\u0026T", got)
	}
}
