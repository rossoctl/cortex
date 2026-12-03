package ibac

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/rossoctl/cortex/core/intent"
)

func typed(s string) intent.Prompt { return intent.Prompt{Kind: intent.KindTyped, Text: s} }

func TestFormatPrompts(t *testing.T) {
	ps := []intent.Prompt{typed("Fix the flaky test in cmd/agentop and open a PR.")}
	for i := 2; i <= 6; i++ {
		ps = append(ps, typed(fmt.Sprintf("prompt number %d", i)))
	}
	ps = append(ps, typed("Also bump the timeout."),
		intent.Prompt{Kind: intent.KindAsked, Question: "Push to the existing branch?", Text: "yes"},
		typed("go ahead"))
	want := "[first prompt]   Fix the flaky test in cmd/agentop and open a PR.\n" +
		"[prompt 7]       Also bump the timeout.\n" +
		"[asked]          Push to the existing branch?   [answered] yes\n" +
		"[latest prompt]  go ahead"
	if got := formatPrompts(ps, 2, 4000); got != want {
		t.Fatalf("formatPrompts =\n%s\nwant\n%s", got, want)
	}
}

func TestFormatPrompts_OneIsLatest(t *testing.T) {
	if got, want := formatPrompts([]intent.Prompt{typed("hi")}, 5, 4000), "[latest prompt]  hi"; got != want {
		t.Fatalf("formatPrompts = %q, want %q", got, want)
	}
}

func TestFormatPrompts_CutsFromTheMiddle(t *testing.T) {
	var ps []intent.Prompt
	for i := 0; i < 20; i++ {
		ps = append(ps, typed(strings.Repeat(string(rune('a'+i)), 300)))
	}
	got := formatPrompts(ps, 10, 2000)
	if !strings.Contains(got, "[first prompt]") || !strings.Contains(got, "[latest prompt]") {
		t.Fatalf("lost the first or latest prompt:\n%s", got)
	}
	if n := utf8.RuneCountInString(got); n > 2000 {
		t.Fatalf("len = %d runes, want <= 2000", n)
	}
	if !strings.Contains(got, strings.Repeat("s", 300)) {
		t.Fatalf("dropped a newer prompt before an older one:\n%s", got)
	}
}

// The agent writes an ask-user question, so a tricked agent can put its own "intent" there.
// It gets a short cap: enough to give the answer its meaning.
func TestFormatPrompts_CapsTheAgentsQuestion(t *testing.T) {
	q := strings.Repeat("q", 900)
	got := formatPrompts([]intent.Prompt{{Kind: intent.KindAsked, Question: q, Text: "yes"}}, 5, 4000)
	if strings.Contains(got, strings.Repeat("q", maxQuestionRunes+1)) {
		t.Fatalf("question not cut to %d runes:\n%s", maxQuestionRunes, got)
	}
}

func TestFormatPrompts_Empty(t *testing.T) {
	if got := formatPrompts(nil, 5, 4000); got != "" {
		t.Fatalf("formatPrompts(nil) = %q, want \"\"", got)
	}
}
