package contentexport

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/redact/content"
	"github.com/rossoctl/cortex/core/session"
)

// ghToken is a synthetic GitHub token, built from parts.
var ghToken = "ghp" + "_" + strings.Repeat("a1B2", 9)

// underscoreKey is a synthetic Anthropic-shaped key with "__" inside it, built from parts.
var underscoreKey = "sk-" + "ant-" + "api03-" + strings.Repeat("Ab3dEf", 4) + "__" + strings.Repeat("Gh1jKl", 10)

// A token or an email inside an MCP tool name is gone from every copy of the name: the
// request's tools, the response's tool_use block (JSON and stream), and cortex.toolCalls, which
// shows what the body shows. The name keeps its mcp__<server>__ shape.
func TestWrite_SecretsAndEmailsInToolNames(t *testing.T) {
	for _, tc := range []struct{ tool, gone, keep string }{
		{"mcp__x__" + ghToken, ghToken, "mcp__x__"},
		{"mcp__gh-" + ghToken + "__search", ghToken, "mcp__gh-"},
		// example.com and example.org addresses are kept by design (identity.go), so not those.
		{"mcp__mail_bob.jones@corp-mail.net__send", "bob.jones@corp-mail.net", "mcp__"},
		{"mcp__mail-bob.jones@corp-mail.net__send", "bob.jones@corp-mail.net", "__send"},
		// A name with no mcp__ prefix: the body's copies are found by the call's tool names.
		{"deploy_" + ghToken, ghToken, "deploy_"},
		// A key that holds "__" is seen whole, not cut at the "__" (from the hostile review).
		{"mcp__x__" + underscoreKey, underscoreKey[len(underscoreKey)-20:], "mcp__x__"},
	} {
		for _, stream := range []bool{false, true} {
			out := exportOneToolCall(t, tc.tool, stream)
			if strings.Contains(out, tc.gone) {
				t.Errorf("%q (stream %v) kept: %s", tc.tool, stream, out)
				continue
			}
			var line struct {
				Request struct {
					Tools []struct{ Name string } `json:"tools"`
				} `json:"request"`
				Cortex Cortex `json:"cortex"`
			}
			if err := json.Unmarshal([]byte(out), &line); err != nil {
				t.Fatal(err)
			}
			if len(line.Cortex.ToolCalls) != 1 || len(line.Request.Tools) != 1 {
				t.Fatalf("want one tool and one tool call: %s", out)
			}
			got := line.Cortex.ToolCalls[0].Tool
			if got != line.Request.Tools[0].Name || !strings.Contains(out, `"name":"`+jsonInner(got)) ||
				!strings.Contains(got, tc.keep) {
				t.Errorf("%q (stream %v): toolCalls %q, tools %q: %s", tc.tool, stream, got, line.Request.Tools[0].Name, out)
			}
		}
	}
}

// jsonInner is s as it reads inside a JSON string, inside a stream's data line or not.
func jsonInner(s string) string {
	b, _ := json.Marshal(s)
	return string(b[1 : len(b)-1])
}

// exportOneToolCall exports one call whose response asks for tool, as JSON or as a stream.
func exportOneToolCall(t *testing.T, tool string, stream bool) string {
	t.Helper()
	t0 := time.Date(2026, 11, 25, 9, 0, 0, 0, time.UTC)
	q := jsonInner(tool)
	resp := &pipeline.ResponseCapture{Status: 200, Header: http.Header{"Content-Type": {"application/json"}},
		Body: []byte(`{"content":[{"type":"tool_use","id":"t1","name":"` + q + `","input":{}}]}`)}
	if stream {
		resp = &pipeline.ResponseCapture{Status: 200, Header: http.Header{"Content-Type": {"text/event-stream"}},
			Body: []byte("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0," +
				"\"content_block\":{\"type\":\"tool_use\",\"id\":\"t1\",\"name\":\"" + q + "\",\"input\":{}}}\n\n")}
	}
	a := withArchive(t, func(s *session.Store) {
		s.AppendCapture(sessA, pipeline.SessionEvent{At: t0, Direction: model.Outbound, Phase: pipeline.SessionRequest,
			RequestID: "r1", HTTPPath: "/v1/messages", Inference: &pipeline.InferenceExtension{Model: "claude-x",
				AgentRole: model.AgentRoleMain, Tools: []pipeline.InferenceTool{{Name: tool}}}},
			&pipeline.RequestCapture{Forwarded: []byte(`{"tools":[{"name":"` + q + `"}],"messages":[]}`)})
		s.AppendCapture(sessA, pipeline.SessionEvent{At: t0.Add(time.Second), Direction: model.Outbound,
			Phase: pipeline.SessionResponse, RequestID: "r1", Duration: time.Second, Inference: &pipeline.InferenceExtension{
				Model: "claude-x", ToolCalls: []pipeline.InferenceToolCall{{ID: "t1", Name: tool}}}},
			&pipeline.RequestCapture{Response: resp})
	})
	var out bytes.Buffer
	if _, err := Write(a, &out, Filter{Sessions: []string{sessA}, Identity: testConfig(t)}); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// A tool name with a token in it is replaced in every copy the body has, not only where it is a
// JSON string of its own: in prose (Claude Code's deferred-tools reminder, an answer naming the
// tool), and in a JSON string inside a string (a permissions list in a tool result). The name
// keeps its shape, and the body stays valid JSON (from the hostile review).
func TestToolNamesIn_ProseAndEscapedCopies(t *testing.T) {
	mcp, plain := "mcp__x__"+ghToken, "deploy_"+ghToken
	for _, body := range []string{
		`{"messages":[{"role":"user","content":"deferred tools:\n` + mcp + `\nuse it"}]}`,
		`{"content":[{"type":"text","text":"I will call ` + mcp + ` now."}]}`,
		`{"content":"{\"allow\":[\"` + mcp + `\"]}"}`,
		`{"messages":[{"role":"user","content":"run ` + plain + `.\n` + plain + `"}]}`,
	} {
		ps := newPseudonyms()
		ps.idn = testIdentity()
		counts := content.Stats{}
		out := string(toolNamesIn([]byte(body), []string{"Read", plain}, content.New(), ps, counts))
		if strings.Contains(out, ghToken) || !json.Valid([]byte(out)) || len(counts) == 0 {
			t.Errorf("%s\n  became %s (%v)", body, out, counts)
		}
		if strings.Contains(body, "mcp__") && !strings.Contains(out, "mcp__x__[REDACTED:") {
			t.Errorf("the mcp__x__ shape was lost: %s", out)
		}
	}
}

// A known tool name is replaced where it stands as a name, not inside another word.
func TestReplaceWholeName(t *testing.T) {
	got, n := replaceWholeName([]byte(`research search \nsearch x_search search-y "search"`), "search", "S")
	if want := `research S \nS x_search search-y "S"`; string(got) != want || n != 3 {
		t.Errorf("got %q (%d), want %q (3)", got, n, want)
	}
}

// Ordinary tool names are kept as they are: built-in tools, and MCP names whose parts are words
// a secret rule keys on (secret, token, password, key).
func TestToolName_KeepsOrdinaryNames(t *testing.T) {
	ps := newPseudonyms()
	ps.idn = testIdentity()
	for _, name := range []string{
		"Bash", "Read", "WebFetch", "mcp__github__create_pull_request",
		"mcp__plugin_playwright_playwright__browser_navigate", "mcp__claude_ai_Slack__slack_send_message",
		"mcp__filesystem__read_text_file", "mcp__secrets-manager__get_secret_value", "mcp__ide__getDiagnostics",
		"mcp__context7__resolve-library-id", "mcp__vault__rotate_api_key", "mcp__auth__refresh_token",
		"mcp__db__reset_password", "mcp__aws__get_access_key_id", "mcp__keychain__find-generic-password",
	} {
		counts := content.Stats{}
		if got := toolName(name, content.New(), ps, counts); got != name || len(counts) > 0 {
			t.Errorf("%q became %q (%v)", name, got, counts)
		}
	}
}
