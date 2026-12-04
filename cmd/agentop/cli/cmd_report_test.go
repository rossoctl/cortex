package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
)

// reportServer is a proxy holding one session, "sess-abcd1234", with one exchange, and no
// timeline. Paths it does not serve answer 404.
func reportServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/sessions":
			json.NewEncoder(w).Encode(map[string]any{"sessions": []session.SessionSummary{ //nolint:errcheck // a test server
				{ID: "sess-abcd1234", Title: "a report fixture", Agent: "claude-code", EventCount: 2, CostMicros: 1_500_000},
			}})
		case "/v1/sessions/sess-abcd1234":
			json.NewEncoder(w).Encode(pipeline.SessionView{ID: "sess-abcd1234", Events: []pipeline.SessionEvent{ //nolint:errcheck // a test server
				{Seq: 1, Direction: pipeline.Outbound, Phase: pipeline.SessionRequest, Host: "api.test", RequestID: "r1"},
				{Seq: 2, Direction: pipeline.Outbound, Phase: pipeline.SessionResponse, Host: "api.test", RequestID: "r1", StatusCode: 200},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// runReportArgs runs `agentop report ARGS` with a home of its own, so no title file or local
// config of the machine's is read.
func runReportArgs(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	var out, errOut strings.Builder
	code = runReport(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestRunReport_Exits(t *testing.T) {
	srv := reportServer(t)
	for _, tc := range []struct {
		name string
		args []string
		code int
		// in is text stdout or stderr must hold.
		in string
	}{
		{"no action", nil, 2, "Usage:"},
		{"an unknown action", []string{"pane"}, 2, `unknown action "pane"`},
		{"help", []string{"help"}, 0, "Usage:"},
		{"--help", []string{"--help"}, 0, "Usage:"},
		{"events without --session", []string{"events", "--endpoint", srv.URL}, 2, "--session is required"},
		// Refused before the endpoint is looked for: there is none here.
		{"an unknown column", []string{"events", "--session", "x", "--columns", "#,nope"}, 2, `unknown column "nope"`},
		{"a sort on #", []string{"events", "--session", "x", "--sort", "#"}, 2, "arrival order"},
		{"an argument", []string{"sessions", "extra"}, 2, `unexpected argument "extra"`},
		{"--columns list", []string{"events", "--columns", "list"}, 0, "DURATION"},
		{"no proxy configured", []string{"sessions", "--skip-claude-metadata"}, 1, "no --endpoint given"},
		{"a session the proxy lacks", []string{"events", "--endpoint", srv.URL, "--session", "zzzz", "--skip-claude-metadata"},
			1, `no such session "zzzz"`},
		{"sessions", []string{"sessions", "--endpoint", srv.URL, "--skip-claude-metadata"}, 0, "sess-abcd1234  a report fixture"},
		{"events by the end of an id", []string{"events", "--endpoint", srv.URL, "--session", "abcd1234", "--skip-claude-metadata"},
			0, "SESSION $1.50"},
		{"sessions --columns list", []string{"sessions", "--columns", "list"}, 0, "CTX(1M)"},
		// Refused before the endpoint is looked for, as for events.
		{"a sessions column unknown", []string{"sessions", "--columns", "session,nope"}, 2, `unknown column "nope"`},
		{"a sessions sort direction unknown", []string{"sessions", "--sort", "cost:down"}, 2, "asc or desc"},
		{"sessions by columns and sort", []string{"sessions", "--endpoint", srv.URL, "--columns", "session,cost",
			"--sort", "cost:desc", "--skip-claude-metadata"}, 0, "SESSION        COST▼\nsess-abcd1234  $1.50"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out, errOut := runReportArgs(t, tc.args...)
			if code != tc.code {
				t.Errorf("exit = %d, want %d\nstdout:\n%s\nstderr:\n%s", code, tc.code, out, errOut)
			}
			if !strings.Contains(out+errOut, tc.in) {
				t.Errorf("output lacks %q\nstdout:\n%s\nstderr:\n%s", tc.in, out, errOut)
			}
		})
	}
}

// Neither report starts with the viewer's name, and --skip-summary takes the events report's
// first line away.
func TestRunReport_FirstLines(t *testing.T) {
	srv := reportServer(t)
	for _, tc := range []struct {
		name  string
		args  []string
		first string
	}{
		{"sessions", []string{"sessions"}, "SESSION  "},
		{"events", []string{"events", "--session", "abcd1234"}, "a report fixture (sess-abcd1234) · SESSION $1.50 · as of "},
		{"events --skip-summary", []string{"events", "--session", "abcd1234", "--skip-summary"}, "#  "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out, errOut := runReportArgs(t, append(tc.args, "--endpoint", srv.URL, "--skip-claude-metadata")...)
			if code != 0 || !strings.HasPrefix(out, tc.first) {
				t.Errorf("exit = %d, want 0 and stdout starting %q\nstdout:\n%s\nstderr:\n%s", code, tc.first, out, errOut)
			}
		})
	}
}

// A report with no rows still succeeds (R3).
func TestRunReport_AnAgentWithNoSessionsExitsZero(t *testing.T) {
	srv := reportServer(t)
	code, out, errOut := runReportArgs(t, "sessions", "--endpoint", srv.URL, "--agent", "codex", "--skip-claude-metadata")
	if code != 0 || !strings.Contains(out, "No session belongs to codex.") {
		t.Errorf("exit = %d\nstdout:\n%s\nstderr:\n%s", code, out, errOut)
	}
}
