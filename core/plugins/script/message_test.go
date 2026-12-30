package script

import (
	"net/http"
	"os"
	"strconv"
	"testing"

	"github.com/rossoctl/cortex/core/peerproc"
	"github.com/rossoctl/cortex/core/pipeline"
)

// A refused edit must leave nothing applied: the whole map is validated
// before any header is set, whatever order the map iterates in.
func TestApplyHeaders_ARefusedEditLeavesNothingApplied(t *testing.T) {
	for i := 0; i < 100; i++ {
		h := http.Header{}
		e := &edits{SetHeaders: map[string]string{
			"X-One": "1", "X-Two": "2", "X-Three": "3",
			"Authorization": "Bearer stolen",
		}}
		if err := applyHeaders(h, e); err == nil {
			t.Fatal("expected the secret header to be refused")
		}
		for k := range e.SetHeaders {
			if k != "Authorization" && h.Get(k) != "" {
				t.Fatalf("iteration %d: refused edit left %s applied", i, k)
			}
		}
	}
}

// A CR or LF in a name or value would make net/http refuse the outbound
// request — a 502 despite fail-open — so the edit is refused before it lands.
func TestApplyHeaders_RejectsInvalidNamesAndValues(t *testing.T) {
	cases := []struct {
		name string
		e    *edits
	}{
		{"name with CR LF", &edits{SetHeaders: map[string]string{"X-Ok": "1", "Bad\r\nName": "v"}}},
		{"value with CR LF", &edits{SetHeaders: map[string]string{"X-Ok": "1", "X-Bad": "v\r\n"}}},
	}
	for _, c := range cases {
		h := http.Header{}
		if err := applyHeaders(h, c.e); err == nil {
			t.Errorf("%s: expected a refusal", c.name)
		}
		if h.Get("X-Ok") != "" {
			t.Errorf("%s: refused edit left X-Ok applied", c.name)
		}
	}
}

// A script reads Cortex's own main-turn decision rather than repeating its rules.
func TestRequestMessage_SaysWhetherItIsTheMainTurn(t *testing.T) {
	tools := []pipeline.InferenceTool{{Name: "Bash"}}
	cases := []struct {
		name    string
		inf     *pipeline.InferenceExtension
		headers http.Header
		want    bool
	}{
		{"the main turn", &pipeline.InferenceExtension{AgentRole: pipeline.AgentRoleMain, Tools: tools}, nil, true},
		{"a subagent", &pipeline.InferenceExtension{AgentRole: pipeline.AgentRoleSubagent, Tools: tools}, nil, false},
		{"a teammate", &pipeline.InferenceExtension{AgentRole: pipeline.AgentRoleMain, Tools: tools},
			http.Header{"X-Claude-Code-Agent-Id": {"agent-1"}}, false},
		{"a side call with no tools", &pipeline.InferenceExtension{AgentRole: pipeline.AgentRoleMain}, nil, false},
		{"a suggestion call", &pipeline.InferenceExtension{AgentRole: pipeline.AgentRoleMain, Tools: tools,
			Messages: []pipeline.InferenceMessage{{Role: "user", Content: "[SUGGESTION MODE: suggest what the user might type next]"}}}, nil, false},
		{"no inference", nil, nil, false},
	}
	for _, c := range cases {
		pctx := &pipeline.Context{Headers: c.headers}
		pctx.Extensions.Inference = c.inf
		msg, _ := requestMessage(pctx)
		if got := msg["request"].(map[string]any)["main_turn"]; got != c.want {
			t.Errorf("%s: main_turn = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestResponseMessage_SaysWhetherTheClientHungUp(t *testing.T) {
	for _, gone := range []bool{true, false} {
		pctx := &pipeline.Context{}
		if gone {
			pctx.MarkClientGone()
		}
		msg, _ := responseMessage(pctx, true, &streamState{})
		if got := msg["response"].(map[string]any)["interrupted"] == true; got != gone {
			t.Errorf("client gone %v: interrupted = %v", gone, got)
		}
	}
}

func TestRequestMessage_CarriesTheProjectCortexPinned(t *testing.T) {
	for _, project := range []string{"~/src/repo", ""} {
		pctx := &pipeline.Context{}
		pctx.SetProject(project)
		msg, _ := requestMessage(pctx)
		got, sent := msg["session"].(map[string]any)["project"]
		if sent != (project != "") || (sent && got != project) {
			t.Errorf("project %q: sent %v as %v", project, sent, got)
		}
	}
}

func TestRequestMessage_CarriesTheConnectionsProcess(t *testing.T) {
	cases := []struct {
		name, proc, client string
		pid, start         int64
	}{
		{"the attributed process", "4242.1700000000", "", 4242, 1700000000},
		{"a worker under its launcher", "4242.1700000000", "4300.1700000500", 4300, 1700000500},
		{"no process", "", "", 0, 0},
		{"a key that does not parse", "agent", "", 0, 0},
	}
	for _, c := range cases {
		pctx := &pipeline.Context{}
		pctx.SetAttribution(c.proc, c.client, "")
		msg, _ := requestMessage(pctx)
		s := msg["session"].(map[string]any)
		if c.pid == 0 {
			if _, sent := s["pid"]; sent {
				t.Errorf("%s: sent pid %v", c.name, s["pid"])
			}
			continue
		}
		if s["pid"] != c.pid || s["pid_start"] != c.start {
			t.Errorf("%s: pid %v start %v, want %d %d", c.name, s["pid"], s["pid_start"], c.pid, c.start)
		}
	}
}

func TestRequestMessage_CarriesTheProcessesWorkingDirectory(t *testing.T) {
	want, err := peerproc.Cwd(int32(os.Getpid()))
	if err != nil {
		t.Skipf("no working directory lookup here: %v", err)
	}
	pctx := &pipeline.Context{}
	pctx.SetAttribution(strconv.Itoa(os.Getpid())+".1", "", "")
	msg, _ := requestMessage(pctx)
	if got := msg["session"].(map[string]any)["cwd"]; got != want {
		t.Errorf("cwd = %v, want %q", got, want)
	}
}
