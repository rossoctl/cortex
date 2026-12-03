package ibac

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/rossoctl/cortex/core/intent"
)

// maxPromptRunes caps each typed prompt, question and answer in the judge's intent.
const maxPromptRunes = 1000

// maxQuestionRunes caps an ask-user question. The agent writes it, so it is not the human's
// intent: keep only enough to give the answer its meaning.
const maxQuestionRunes = 200

// formatPrompts writes the human's prompts as a labeled list for the judge, oldest first:
//
//	[first prompt]   Fix the flaky test in cmd/agentop and open a PR.
//	[prompt 7]       Also bump the timeout.
//	[asked]          Push to the existing branch?   [answered] yes
//	[latest prompt]  go ahead
//
// It keeps the first typed prompt, the newest recent typed prompts and every asked entry.
// Above maxChars runes it drops the oldest kept entry that is not the first or the latest
// typed prompt, then cuts the text. "" when ps holds no prompt.
func formatPrompts(ps []intent.Prompt, recent, maxChars int) string {
	typedTotal := 0
	for _, p := range ps {
		if p.Kind == intent.KindTyped {
			typedTotal++
		}
	}
	type line struct {
		text string
		keep bool // the first or the latest typed prompt: never dropped
	}
	var lines []line
	n := 0
	for _, p := range ps {
		if p.Kind == intent.KindAsked {
			lines = append(lines, line{text: fmt.Sprintf("%-17s%s   [answered] %s", "[asked]",
				preview(p.Question, maxQuestionRunes), preview(p.Text, maxPromptRunes))})
			continue
		}
		n++
		var label string
		switch {
		case n == typedTotal:
			label = "[latest prompt]"
		case n == 1:
			label = "[first prompt]"
		case n > typedTotal-recent:
			label = fmt.Sprintf("[prompt %d]", n)
		default:
			continue
		}
		lines = append(lines, line{text: fmt.Sprintf("%-17s%s", label, preview(p.Text, maxPromptRunes)),
			keep: n == 1 || n == typedTotal})
	}
	join := func() string {
		out := make([]string, len(lines))
		for i, l := range lines {
			out[i] = l.text
		}
		return strings.Join(out, "\n")
	}
	s := join()
	for utf8.RuneCountInString(s) > maxChars {
		i := 0
		for i < len(lines) && lines[i].keep {
			i++
		}
		if i == len(lines) {
			// preview adds one rune ("…"), so cut one short to stay within maxChars.
			return preview(s, maxChars-1)
		}
		lines = append(lines[:i], lines[i+1:]...)
		s = join()
	}
	return s
}
