package contentexport

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
	"github.com/rossoctl/cortex/core/session/toolpair"
)

var update = flag.Bool("update", false, "rewrite the golden files")

// goldenSession is a SYNTHETIC Claude Code session (C27): a tool loop, a parallel batch of two
// calls, a subagent's call, and a retried request (an overloaded answer, then the same request
// again). Times are fixed so the export is byte-stable.
func goldenSession(s *session.Store) {
	t0 := time.Date(2026, 11, 25, 9, 0, 0, 0, time.UTC)
	at := func(sec int) time.Time { return t0.Add(time.Duration(sec) * time.Second) }
	n := 0
	exchange := func(req, resp *pipeline.InferenceExtension, sec int, status int, body string, reqBody string) {
		n++
		id := "r" + string(rune('0'+n))
		s.AppendCapture(sessA, pipeline.SessionEvent{At: at(sec), Direction: model.Outbound, Phase: pipeline.SessionRequest,
			RequestID: id, HTTPPath: "/v1/messages", Inference: req},
			&pipeline.RequestCapture{Forwarded: []byte(reqBody)})
		s.AppendCapture(sessA, pipeline.SessionEvent{At: at(sec + 2), Direction: model.Outbound, Phase: pipeline.SessionResponse,
			RequestID: id, Inference: resp, Duration: 2 * time.Second},
			&pipeline.RequestCapture{Response: &pipeline.ResponseCapture{Status: status,
				Header: map[string][]string{"Content-Type": {"application/json"}}, Body: []byte(body)}})
	}
	// The requests list their tools, as an agent's do: one with none is a side call, which toolpair skips.
	tools := []pipeline.InferenceTool{{Name: "Read"}, {Name: "Grep"}, {Name: "Glob"}, {Name: "Bash"}}
	main := func(results ...pipeline.InferenceToolResult) *pipeline.InferenceExtension {
		return &pipeline.InferenceExtension{Model: "claude-x", AgentRole: model.AgentRoleMain, ToolResults: results, Tools: tools}
	}
	sub := func(results ...pipeline.InferenceToolResult) *pipeline.InferenceExtension {
		return &pipeline.InferenceExtension{Model: "claude-x", AgentRole: model.AgentRoleSubagent, ToolResults: results, Tools: tools}
	}
	asks := func(calls ...pipeline.InferenceToolCall) *pipeline.InferenceExtension {
		return &pipeline.InferenceExtension{Model: "claude-x", ToolCalls: calls}
	}
	res := func(id string) pipeline.InferenceToolResult {
		return pipeline.InferenceToolResult{ToolUseID: id, Content: "ok"}
	}
	failed := func(id string) pipeline.InferenceToolResult {
		return pipeline.InferenceToolResult{ToolUseID: id, Content: "exit status 1", IsError: true}
	}
	call := func(id, name string) pipeline.InferenceToolCall {
		return pipeline.InferenceToolCall{ID: id, Name: name, Arguments: `{"path":"a.go"}`}
	}
	// A tool loop: one call, its result, then a parallel batch of two.
	exchange(main(), asks(call("t1", "Read")), 0, 200, `{"content":[{"type":"tool_use","id":"t1","name":"Read"}]}`, `{"messages":[{"role":"user","content":"read a.go"}]}`)
	exchange(main(res("t1")), asks(call("t2", "Grep"), call("t3", "Glob")), 5, 200, `{"content":[{"type":"tool_use","id":"t2"},{"type":"tool_use","id":"t3"}]}`, `{"messages":[{"role":"user","content":"t1 result"}]}`)
	// A subagent's call.
	exchange(sub(), asks(call("t4", "Bash")), 10, 200, `{"content":[{"type":"tool_use","id":"t4","name":"Bash"}]}`, `{"messages":[{"role":"user","content":"subagent task"}]}`)
	exchange(sub(failed("t4")), asks(), 15, 200, `{"content":[{"type":"text","text":"done"}]}`, `{"messages":[{"role":"user","content":"t4 result"}]}`)
	// The batch's results, an overloaded answer, and the retry.
	exchange(main(res("t2"), res("t3")), asks(), 20, 529, `{"type":"error","error":{"type":"overloaded_error"}}`, `{"messages":[{"role":"user","content":"t2 t3 results"}]}`)
	exchange(main(res("t2"), res("t3")), asks(), 25, 200, `{"content":[{"type":"text","text":"all done"}]}`, `{"messages":[{"role":"user","content":"t2 t3 results"}]}`)
}

// The wire export of the synthetic session matches its golden file, and each line's toolCalls
// match toolpair.Calls on the same events, field for field (C27).
func TestWrite_Golden(t *testing.T) {
	a := withArchive(t, goldenSession)
	var out bytes.Buffer
	if _, err := Write(a, &out, Filter{Sessions: []string{sessA}, Identity: testConfig(t)}); err != nil {
		t.Fatal(err)
	}
	golden := filepath.Join("testdata", "wire.golden.jsonl")
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, out.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("%v (run with -update to write it)", err)
	}
	if !bytes.Equal(bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n")), out.Bytes()) {
		t.Errorf("the export differs from %s:\n%s", golden, out.String())
	}

	// The toolCalls of each line, against toolpair.Calls on the archived events.
	var events []model.SessionEvent
	_ = a.Earlier(sessA, 0, func(e *model.SessionEvent) bool { events = append([]model.SessionEvent{*e}, events...); return true })
	want2 := map[uint64][]ToolCall{}
	for _, c := range toolpair.Calls(events, toolpair.Options{Arguments: true}).Calls {
		tc := ToolCall{CallIndex: c.CallIndex, Tool: c.Name, StartedAt: c.Start.UTC(), EndReason: string(c.EndReason), IsError: c.IsError}
		if c.End != nil {
			tc.DurationMs = c.End.Sub(c.Start).Milliseconds()
		}
		want2[c.CallSeq] = append(want2[c.CallSeq], tc)
	}
	got := 0
	byTool := map[string]ToolCall{}
	joined := 0
	for _, l := range bytes.Split(bytes.TrimSpace(out.Bytes()), []byte("\n")) {
		var line Line
		if err := json.Unmarshal(l, &line); err != nil {
			t.Fatal(err)
		}
		got += len(line.Cortex.ToolCalls)
		for _, tc := range line.Cortex.ToolCalls {
			byTool[tc.Tool] = tc
		}
		// Every call here has a response, recorded right after its request. Its responseSeq is
		// the callSeq toolpair (and so the content-free export) gives the calls it asked for.
		if line.Cortex.ResponseSeq != line.Cortex.Seq+1 {
			t.Errorf("line seq %d: responseSeq %d, want %d", line.Cortex.Seq, line.Cortex.ResponseSeq, line.Cortex.Seq+1)
		}
		if w := want2[line.Cortex.ResponseSeq]; len(w) > 0 {
			joined += len(w)
			if len(w) != len(line.Cortex.ToolCalls) {
				t.Errorf("responseSeq %d: %d calls on the line, toolpair callSeq has %d", line.Cortex.ResponseSeq, len(line.Cortex.ToolCalls), len(w))
			}
		}
	}
	if joined != 4 {
		t.Errorf("calls found by responseSeq = callSeq: %d, want 4", joined)
	}
	n := 0
	for _, v := range want2 {
		n += len(v)
	}
	if got != n || n != 4 {
		t.Errorf("tool calls on the lines: %d, toolpair: %d, want 4", got, n)
	}

	// Each call starts when the response that asked for it ended (its request's time plus the
	// response's 2 s), and only the call whose result said so is an error.
	t0 := time.Date(2026, 11, 25, 9, 0, 0, 0, time.UTC)
	for _, w := range []struct {
		tool    string
		start   int
		isError bool
	}{{"Read", 2, false}, {"Grep", 7, false}, {"Glob", 7, false}, {"Bash", 12, true}} {
		tc, ok := byTool[w.tool]
		if !ok {
			t.Errorf("no %s call on the lines", w.tool)
			continue
		}
		if want := t0.Add(time.Duration(w.start) * time.Second); !tc.StartedAt.Equal(want) || tc.IsError != w.isError {
			t.Errorf("%s: startedAt %v isError %v, want %v and %v", w.tool, tc.StartedAt, tc.IsError, want, w.isError)
		}
	}
}
