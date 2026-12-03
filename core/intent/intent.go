// Package intent finds the text that a human typed in an agent's inference request. These
// rules decide what IBAC treats as the human's words, one rule for each agent (Claude Code,
// Bob, OpenCode, Pi). A client with no rule gives no prompts. The rules use the tags and
// wrappers that each agent puts around text that it adds. A tag shows where text came from,
// but it does not prove it: a human can type a tag, and a tool can write text with no tag.
// The result of an ask-user tool is trusted by the tool name only.
package intent

import (
	"encoding/json"
	"strings"

	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/session/timeline"
	"github.com/rossoctl/cortex/core/session/toolpair"
)

// Kind tells a typed prompt from an answer to an ask-user tool.
type Kind string

const (
	KindTyped Kind = "typed" // text the human typed
	KindAsked Kind = "asked" // an ask-user tool's question and the human's answer
)

// Prompt is one thing that the human said.
type Prompt struct {
	Kind     Kind
	Text     string // KindTyped: the typed text. KindAsked: the answer.
	Question string // KindAsked only
}

// MainTurn reports whether an outbound inference request is a main-agent turn: not a
// subagent, with a tool manifest, and not a side call (progress label, away recap, suggestion
// mode). The manifest rule drops title calls, classifiers and monitors.
func MainTurn(subagent string, inf *model.InferenceExtension) bool {
	return inf != nil && subagent == "" && inf.AgentRole != model.AgentRoleSubagent &&
		(len(inf.Tools) > 0 || inf.ToolCount > 0) &&
		!toolpair.IsSideCall(inf) && !timeline.IsSuggestionCall(inf.Messages)
}

// IsMainTurnEvent reports whether e is an outbound inference request that MainTurn accepts.
func IsMainTurnEvent(e *model.SessionEvent) bool {
	return e.Direction == model.Outbound && e.Phase == model.SessionRequest && e.Inference != nil &&
		MainTurn(e.Subagent, e.Inference)
}

// typedRule gives the typed text of the user message at index i, or "".
type typedRule func(inf *model.InferenceExtension, i int) string

var typedRules = map[string]typedRule{
	"claude-code": claudeCodeText,
	"bob":         bobText,
	"opencode":    func(inf *model.InferenceExtension, i int) string { return timeline.HumanText(inf.Messages[i].Content) },
	"pi":          func(inf *model.InferenceExtension, i int) string { return strings.TrimSpace(inf.Messages[i].Content) },
}

// askUserTools names each client's ask-user tool. A client with no entry has none (or none
// measured).
var askUserTools = map[string]string{"claude-code": "AskUserQuestion", "opencode": "question"}

// Prompts returns the human prompts of one main-agent request, oldest first. client is
// model.EventClient.Name ("claude-code", "bob", "opencode", "pi"). nil for any other client.
func Prompts(client string, inf *model.InferenceExtension) []Prompt {
	rule := typedRules[client]
	if rule == nil || inf == nil {
		return nil
	}
	asked := askCalls(askUserTools[client], inf.HistoryToolCalls)
	var out []Prompt
	for i, m := range inf.Messages {
		for _, id := range resultIDs(m) {
			q, ok := asked[id]
			if !ok {
				continue
			}
			if a := answer(inf, m, id); a != "" {
				out = append(out, Prompt{Kind: KindAsked, Text: a, Question: q})
			}
		}
		if m.Role != "user" {
			continue
		}
		if t := rule(inf, i); t != "" {
			out = append(out, Prompt{Kind: KindTyped, Text: t})
		}
	}
	return out
}

// claudeCodeText applies the timeline's Claude Code rules. In a message that carries tool
// results, only a queued message, the text after an interrupt, or a rejection's reason is
// typed. A slash command gives its name and arguments only: the expanded body is file text.
func claudeCodeText(inf *model.InferenceExtension, i int) string {
	m := inf.Messages[i]
	if prev := i - 1; prev >= 0 && inf.Messages[prev].Role == "assistant" && inf.Messages[prev].ToolUseIDs != "" {
		if t := timeline.QueuedText(m.Content); t != "" {
			return t
		}
		if t := timeline.AfterInterrupt(m.Content); t != "" {
			return t
		}
		return timeline.RejectedReason(inf.Messages[prev].ToolUseIDs, inf.ToolResults)
	}
	// A slash command: a whole <command-name> block that no other injected block holds. A tag
	// quoted inside a reminder or a tool output is not typed. Read the name and the arguments
	// from the raw text: the arguments are typed, and can hold any tag.
	if k := strings.Index(m.Content, "<command-name>"); k >= 0 && strings.Contains(m.Content[k:], "</command-name>") &&
		!timeline.InsideInjected(m.Content[:k]) {
		cmd := m.Content[k:]
		return strings.TrimSpace(tagText(cmd, "command-name") + " " + tagText(cmd, "command-args"))
	}
	return timeline.HumanText(m.Content)
}

// bobText is the trimmed body of the first <user_query> block that is not in Bob's
// <environment_details> block. Bob writes the environment block, then one <user_query>, then
// the mentioned files. Hook text can come before or after the block. A block after the first
// <user_query> is in a mentioned file. A repo controls text in the block (file paths, branch
// and mode names), and a line in that text can forge the block's close. Bob writes the real
// close after it, so a close line after the query gives "". With no other typed prompt, IBAC
// then applies no_intent_policy (default allow: the judge is skipped).
// shortcut: hook text is trusted, and a close line that a mentioned file or the typed text
// holds also gives "". Upgrade when Bob escapes the block.
func bobText(inf *model.InferenceExtension, i int) string {
	s := inf.Messages[i].Content + "\n" // a close on the last line is a close line
	k := strings.Index(s, "<environment_details>")
	const closeLine = "\n</environment_details>\n"
	skipped := false
	if q := strings.Index(s, "<user_query>"); k >= 0 && (q < 0 || k < q) {
		var ok bool
		if _, s, ok = strings.Cut(s[k:], closeLine); !ok {
			return ""
		}
		skipped = true
	}
	_, after, ok := strings.Cut(s, "<user_query>")
	if !ok {
		return ""
	}
	body, _, ok := strings.Cut(after, "</user_query>")
	if !ok || skipped && strings.Contains(after, closeLine) {
		return ""
	}
	return strings.TrimSpace(body)
}

// tagText is the trimmed text inside the first <tag>...</tag> of s, or "".
func tagText(s, tag string) string {
	_, after, ok := strings.Cut(s, "<"+tag+">")
	if !ok {
		return ""
	}
	body, _, _ := strings.Cut(after, "</"+tag+">")
	return strings.TrimSpace(body)
}

// askCalls maps the id of each call to the ask-user tool name to its question.
func askCalls(name string, calls []model.InferenceToolCall) map[string]string {
	if name == "" {
		return nil
	}
	m := map[string]string{}
	for _, c := range calls {
		if c.Name == name && c.ID != "" {
			m[c.ID] = question(c.Arguments)
		}
	}
	return m
}

// question is every top-level "question" string of args and of the elements of a top-level
// "questions" array, joined by " / ". With none, it is the first 300 runes of args.
func question(args string) string {
	var v struct {
		Question  any   `json:"question"`
		Questions []any `json:"questions"`
	}
	var qs []string
	add := func(x any) {
		if s, ok := x.(string); ok && strings.TrimSpace(s) != "" {
			qs = append(qs, strings.TrimSpace(s))
		}
	}
	if json.Unmarshal([]byte(args), &v) == nil {
		add(v.Question)
		for _, e := range v.Questions {
			if o, ok := e.(map[string]any); ok {
				add(o["question"])
			}
		}
	}
	if len(qs) == 0 {
		if r := []rune(args); len(r) > 300 {
			return string(r[:300])
		}
		return args
	}
	return strings.Join(qs, " / ")
}

// resultIDs are the ids of the tool results that m carries: an Anthropic user message's
// tool_result blocks, or a chat-completions "role":"tool" message.
func resultIDs(m model.InferenceMessage) []string {
	switch {
	case m.Role == "tool" && m.ToolUseID != "":
		return []string{m.ToolUseID}
	case m.Role == "user" && m.ToolUseIDs != "":
		return strings.Split(m.ToolUseIDs, ", ")
	}
	return nil
}

// answer is the trimmed result for the call id: from ToolResults, else the "role":"tool"
// message's own Content.
func answer(inf *model.InferenceExtension, m model.InferenceMessage, id string) string {
	for _, r := range inf.ToolResults {
		if r.ToolUseID == id {
			return strings.TrimSpace(r.Content)
		}
	}
	if m.Role == "tool" {
		return strings.TrimSpace(m.Content)
	}
	return ""
}
