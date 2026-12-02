package contentexport

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
)

// Each line carries the number of the prompt its call serves, as the timeline numbers them: a
// tool loop's calls share their prompt's, and the next thing the person types starts the next.
// Another agent's calls have none: only Claude Code's prompts are derived.
func TestWrite_LinesCarryTheirPrompt(t *testing.T) {
	for _, tc := range []struct {
		client string
		want   []int
	}{{"claude-code", []int{1, 1, 2}}, {"codex", []int{0, 0, 0}}} {
		if got := exportPrompts(t, tc.client); !slices.Equal(got, tc.want) {
			t.Errorf("%s: prompts %v, want %v", tc.client, got, tc.want)
		}
	}
}

func exportPrompts(t *testing.T, client string) []int {
	t.Helper()
	t0 := time.Date(2026, 11, 25, 9, 0, 0, 0, time.UTC)
	msg := func(role, text string) pipeline.InferenceMessage {
		return pipeline.InferenceMessage{Role: role, Content: text}
	}
	tools := []pipeline.InferenceTool{{Name: "Bash"}}
	calls := []struct {
		at      float64
		msgs    []pipeline.InferenceMessage
		results []pipeline.InferenceToolResult
		asks    []pipeline.InferenceToolCall
	}{
		{0, []pipeline.InferenceMessage{msg("user", "fix the failing test")}, nil, []pipeline.InferenceToolCall{{ID: "t1", Name: "Bash"}}},
		{5, []pipeline.InferenceMessage{msg("user", "fix the failing test"), msg("assistant", ""), msg("user", "")},
			[]pipeline.InferenceToolResult{{ToolUseID: "t1", Content: "ok"}}, nil},
		{20, []pipeline.InferenceMessage{msg("user", "fix the failing test"), msg("assistant", ""), msg("user", ""),
			msg("assistant", "done"), msg("user", "now add a test for it")}, nil, nil},
	}
	a := withArchive(t, func(s *session.Store) {
		for i, c := range calls {
			id := "r" + string(rune('1'+i))
			at := t0.Add(time.Duration(c.at * float64(time.Second)))
			s.AppendCapture(sessA, pipeline.SessionEvent{At: at, Direction: model.Outbound, Phase: pipeline.SessionRequest,
				RequestID: id, HTTPPath: "/v1/messages", Client: &pipeline.EventClient{Name: client},
				Inference: &pipeline.InferenceExtension{Model: "claude-x", AgentRole: model.AgentRoleMain, Tools: tools,
					Messages: c.msgs, ToolResults: c.results}},
				&pipeline.RequestCapture{Forwarded: []byte(`{"messages":[]}`)})
			s.AppendCapture(sessA, pipeline.SessionEvent{At: at.Add(time.Second), Direction: model.Outbound,
				Phase: pipeline.SessionResponse, RequestID: id, StatusCode: 200, Duration: time.Second,
				Inference: &pipeline.InferenceExtension{Model: "claude-x", ToolCalls: c.asks}},
				&pipeline.RequestCapture{Response: &pipeline.ResponseCapture{Status: 200,
					Header: http.Header{"Content-Type": {"application/json"}}, Body: []byte(`{"content":[]}`)}})
		}
	})
	var out bytes.Buffer
	if _, err := Write(a, &out, Filter{Sessions: []string{sessA}, Identity: testConfig(t)}); err != nil {
		t.Fatal(err)
	}
	var got []int
	sc := bufio.NewScanner(strings.NewReader(out.String()))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var line struct {
			Cortex Cortex `json:"cortex"`
		}
		if err := json.Unmarshal(sc.Bytes(), &line); err != nil {
			t.Fatal(err)
		}
		got = append(got, line.Cortex.Prompt)
	}
	return got
}
