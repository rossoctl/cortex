package contextguru

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/rossoctl/context-guru/thread"
	"github.com/rossoctl/cortex/core/pipeline"
)

// context-guru #1906. A client that marks every subagent request (Claude Code) sends no agent id on
// its main agent. When a main-agent request with tools matches no thread but continues the thread
// that holds "", the main agent takes "" back and the old holder moves to a p: id. resolveThread
// passes thread.ClientFacts{MarksSubagents} from agent.Identify(pctx.Headers) to get this.

// factsLong makes a message text of n bytes, so the shared prefix outweighs the changed tail.
func factsLong(tag string, n int) string { return tag + strings.Repeat(tag, n/len(tag)) }

// factsBase is a conversation of 6 long messages. A request that shares only its first 3 messages
// is not a rewritten tail of it, so it matches no thread.
func factsBase() []string {
	return []string{factsLong("A", 300), factsLong("B", 300), factsLong("C", 300),
		factsLong("D", 300), factsLong("E", 300), factsLong("F", 300)}
}

// factsConv is an Anthropic request with tools, whose messages alternate user and assistant.
func factsConv(texts ...string) []byte {
	msgs := make([]any, len(texts))
	for i, tx := range texts {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		block := map[string]any{"type": "text", "text": tx}
		if i == len(texts)-1 {
			block["cache_control"] = map[string]any{"type": "ephemeral"}
		}
		msgs[i] = map[string]any{"role": role, "content": []any{block}}
	}
	b, _ := json.Marshal(map[string]any{
		"model": "claude-sonnet-5", "system": "sys", "messages": msgs,
		"tools": []any{map[string]any{"name": "Bash", "input_schema": map[string]any{"type": "object"}}},
	})
	return b
}

// factsLostMain continues factsBase's first 3 messages and then goes its own way.
func factsLostMain(tail ...string) []byte {
	b := factsBase()
	return factsConv(append([]string{b[0], b[1], b[2]}, tail...)...)
}

func factsPctx(body []byte, ua string) *pipeline.Context {
	pctx := inferencePctx("/v1/messages", body)
	if ua != "" {
		pctx.Headers = http.Header{"User-Agent": {ua}}
	}
	return pctx
}

// A Claude Code main thread keeps the thread "" after a re-key: it takes it back from the old holder,
// which moves to a p: id and keeps it on its own next request.
func TestOnRequest_AClaudeCodeMainThreadKeepsThePrimaryAfterAReKey(t *testing.T) {
	p := configured(t, `{}`)

	if id, ok := engineThread(t, p, factsPctx(factsConv(factsBase()...), claudeUA)); !ok || id != thread.Primary {
		t.Fatalf("first request: thread %q (resolved %v), want the primary thread", id, ok)
	}
	rekey := factsPctx(factsLostMain("x1", "x2", "x3", "x4"), claudeUA)
	if id, _ := engineThread(t, p, rekey); id != thread.Primary {
		t.Fatalf("re-keyed main request: thread %q, want the primary thread", id)
	}
	if _, inherits := requireThread(t, rekey).InheritsFrom(); !inherits {
		t.Fatal("re-keyed main request: want InheritsFrom true (the old holder moved to a p: id)")
	}
	// The old holder continues on its p: id and does not take "" back.
	b := append(factsBase(), "a7", "u8")
	own := factsPctx(factsConv(b...), claudeUA)
	if id, _ := engineThread(t, p, own); !strings.HasPrefix(id, "p:") {
		t.Fatalf("old holder's next request: thread %q, want a p: id", id)
	}
	// The new main thread continues on "".
	next := factsPctx(factsLostMain("x1", "x2", "x3", "x4", "x5", "x6"), claudeUA)
	if id, _ := engineThread(t, p, next); id != thread.Primary {
		t.Fatalf("main thread's next request: thread %q, want the primary thread", id)
	}
}

// A client that does not mark its subagents (or sends no User-Agent) keeps the old rule: a request
// that matches no thread gets a p: id and inherits from the holder of "".
func TestOnRequest_AClientThatDoesNotMarkSubagentsKeepsTheOldRule(t *testing.T) {
	for _, tc := range []struct{ name, ua string }{
		{"no user agent", ""},
		{"codex", "codex_cli_rs/0.99.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := configured(t, `{}`)
			if id, _ := engineThread(t, p, factsPctx(factsConv(factsBase()...), tc.ua)); id != thread.Primary {
				t.Fatalf("first request: thread %q, want the primary thread", id)
			}
			fork := factsPctx(factsLostMain("x1", "x2", "x3", "x4"), tc.ua)
			id, _ := engineThread(t, p, fork)
			if !strings.HasPrefix(id, "p:") {
				t.Fatalf("unmarked client: thread %q, want a p: id", id)
			}
			if from, inherits := requireThread(t, fork).InheritsFrom(); !inherits || from != thread.Primary {
				t.Fatalf("unmarked client: InheritsFrom = (%q, %v), want (%q, true)", from, inherits, thread.Primary)
			}
		})
	}
}

func requireThread(t *testing.T, pctx *pipeline.Context) thread.Result {
	t.Helper()
	res, ok := requestThread(pctx)
	if !ok {
		t.Fatal("no thread kept on pctx")
	}
	return res
}
