package contentexport

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
	"github.com/rossoctl/cortex/core/session/archive"
)

var testKey = "sk-" + "ant-" + "api03-" + strings.Repeat("A", 26) + "-" + strings.Repeat("B", 19)

const (
	sessA = "0a7c2f4e-1b3d-4e5f-8a9b-0c1d2e3f4a5b"
	sessB = "1b8d3e5f-2c4e-4f60-9bac-1d2e3f4a5b6c"
	sessC = "2c9e4f60-3d5f-4071-8cbd-2e3f4a5b6c7d"
)

// call appends one model call (request and response, each with its capture) to id.
// testConfig is the identity config the tests export with: a user and a host in no test's text,
// and an empty list folder, so no test reads this machine's own names or lists (main_test.go
// clears the CORTEX_REDACT_* variables).
func testConfig(t *testing.T) IdentityConfig {
	t.Helper()
	return IdentityConfig{Users: []string{"nobodyhere"}, Hosts: []string{"nohost"}, ListDir: t.TempDir()}
}

func call(store *session.Store, id, reqID, reqBody, respBody string) {
	inf := &pipeline.InferenceExtension{Model: "claude-x"}
	store.AppendCapture(id, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest, RequestID: reqID,
		HTTPPath: "/v1/messages", Inference: inf}, &pipeline.RequestCapture{Forwarded: []byte(reqBody)})
	store.AppendCapture(id, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionResponse, RequestID: reqID, Inference: inf},
		&pipeline.RequestCapture{Response: &pipeline.ResponseCapture{Status: 200, Body: []byte(respBody)}})
}

// withArchive builds an archive through fill, flushes it, and reopens it for reading.
func withArchive(t *testing.T, fill func(*session.Store)) *archive.Archive {
	t.Helper()
	root := t.TempDir()
	a, err := archive.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	store := session.New(0, 0, 0)
	store.AddRecorder(a)
	fill(store)
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if a, err = archive.Open(root); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	return a
}

// A session that opted out exports what was recorded before its opt-out and nothing after it
// (C20); a session that is only a marker exports no lines and is reported withheld.
func TestWrite_OptOut(t *testing.T) {
	a := withArchive(t, func(s *session.Store) {
		call(s, sessA, "r1", `{"messages":[{"role":"user","content":"before"}]}`, `{"content":[]}`)
		s.MarkNoRecord(sessA)
		call(s, sessA, "r2", `{"messages":[{"role":"user","content":"after the opt-out"}]}`, `{"content":[]}`)
		call(s, sessB, "r0", `{"messages":[]}`, `{}`)
		s.MarkNoRecord(sessB)
	})
	var out bytes.Buffer
	st, err := Write(a, &out, Filter{Sessions: []string{sessA}, Identity: testConfig(t)})
	if err != nil {
		t.Fatal(err)
	}
	if st.Lines != 1 || strings.Contains(out.String(), "after the opt-out") || !strings.Contains(out.String(), "before") {
		t.Errorf("opted-out session: %d lines: %s", st.Lines, out.String())
	}
}

// A thinking block a redaction changed is marked, by its position in the request: its signature
// no longer matches (C17a).
func TestWrite_RedactedThinkingIsMarked(t *testing.T) {
	req := `{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[` +
		`{"type":"thinking","thinking":"the user's key is ` + testKey + `","signature":"EqQB"},{"type":"text","text":"ok"}]}]}`
	a := withArchive(t, func(s *session.Store) { call(s, sessA, "r1", req, `{"content":[]}`) })
	var out bytes.Buffer
	st, err := Write(a, &out, Filter{Sessions: []string{sessA}, Identity: testConfig(t)})
	if err != nil {
		t.Fatal(err)
	}
	var line Line
	if err := json.Unmarshal(out.Bytes(), &line); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), testKey) || line.Cortex.RedactedThinking == nil ||
		strings.Join(line.Cortex.RedactedThinking.Request, ",") != "messages.1.content.0" || st.ThinkingRedacted != 1 {
		t.Errorf("redactedThinking = %+v (stats %d): %s", line.Cortex.RedactedThinking, st.ThinkingRedacted, out.String())
	}
	if !strings.Contains(out.String(), `"signature":"EqQB"`) {
		t.Errorf("the signature was changed: %s", out.String())
	}
}

// A line's path and model id carry no cloud project or account id, no key and no user name
// (from the hostile review): a Vertex path, a Bedrock inference profile's ARN, URL-encoded in a
// path too.
func TestWrite_PathAndModelAreRedacted(t *testing.T) {
	arn := "arn:aws:bedrock:us-east-1:" + "123456789012" + ":application-inference-profile/abc"
	a := withArchive(t, func(s *session.Store) {
		for i, p := range []string{
			"/v1/projects/acme-secret-proj/locations/us-east5/publishers/anthropic/models/claude-x:streamRawPredict",
			"/model/" + strings.ReplaceAll(arn, ":", "%3A") + "/invoke",
			"/u/bobsmith/v1/messages?key=" + testKey,
		} {
			inf := &pipeline.InferenceExtension{Model: arn}
			s.AppendCapture(sessA, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest, RequestID: fmt.Sprint(i),
				HTTPPath: p, Inference: inf}, &pipeline.RequestCapture{Forwarded: []byte(`{"messages":[]}`)})
		}
	})
	var out bytes.Buffer
	if _, err := Write(a, &out, Filter{Sessions: []string{sessA}, Identity: IdentityConfig{Users: []string{"bobsmith"}, ListDir: noListsDir}}); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"acme-secret-proj", "123456789012", "bobsmith", testKey} {
		if strings.Contains(out.String(), gone) {
			t.Errorf("%q kept: %s", gone, out.String())
		}
	}
	if !strings.Contains(out.String(), "/locations/us-east5/") || !strings.Contains(out.String(), ":application-inference-profile/abc") {
		t.Errorf("too much replaced: %s", out.String())
	}
}

// callResp appends a model call whose response capture is resp (nil: none).
func callResp(store *session.Store, id, reqID string, resp *pipeline.ResponseCapture) {
	inf := &pipeline.InferenceExtension{Model: "claude-x"}
	store.AppendCapture(id, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest, RequestID: reqID,
		HTTPPath: "/v1/messages", Inference: inf}, &pipeline.RequestCapture{Forwarded: []byte(`{"messages":[]}`)})
	ev := pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionResponse, RequestID: reqID, Inference: inf}
	if resp == nil {
		store.Append(id, ev)
		return
	}
	store.AppendCapture(id, ev, &pipeline.RequestCapture{Response: resp})
}

// splitStream is an Anthropic stream whose text block carries testKey cut in two deltas.
func splitStream(prefix string) string {
	d := func(s string) string {
		b, _ := json.Marshal(s)
		return "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":" + string(b) + "}}\n\n"
	}
	return prefix + "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		d("the key "+testKey[:20]) + d(testKey[20:]+" end")
}

// A stream is reassembled whatever its headers say: no content type, a wrong one, a leading
// comment or BOM, or stored gzipped.
func TestWrite_StreamsNotLabelledAsStreams(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte(splitStream("")))
	_ = zw.Close()
	bom := string([]byte{0xef, 0xbb, 0xbf})
	cases := map[string]*pipeline.ResponseCapture{
		"no type":       {Status: 200, Body: []byte(splitStream(""))},
		"comment first": {Status: 200, Body: []byte(splitStream(": ping\n\n"))},
		"BOM first":     {Status: 200, Body: []byte(splitStream(bom))},
		"wrong type":    {Status: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: []byte(splitStream(""))},
		"spaced type":   {Status: 200, Header: http.Header{"Content-Type": {" text/event-stream"}}, Body: []byte(splitStream(""))},
		"gzip, no type": {Status: 200, Header: http.Header{"Content-Encoding": {"gzip"}}, Body: gz.Bytes()},
	}
	for name, resp := range cases {
		a := withArchive(t, func(s *session.Store) { callResp(s, sessA, "r1", resp) })
		var out bytes.Buffer
		if _, err := Write(a, &out, Filter{Sessions: []string{sessA}, Identity: testConfig(t)}); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out.String(), testKey[20:]) {
			t.Errorf("%s: the split key survived: %s", name, out.String())
		}
	}
}

// A call whose response was not captured is marked, as is one whose body has two codings; a
// thinking block in a JSON response a redaction changed is marked too.
func TestWrite_MarksAndThinkingInJSONResponses(t *testing.T) {
	a := withArchive(t, func(s *session.Store) {
		callResp(s, sessA, "r1", nil)
		callResp(s, sessA, "r2", &pipeline.ResponseCapture{Status: 200,
			Header: http.Header{"Content-Encoding": {"identity", "gzip"}}, Body: []byte("x " + testKey)})
		callResp(s, sessA, "r3", &pipeline.ResponseCapture{Status: 200, Header: http.Header{"Content-Type": {"application/json"}},
			Body: []byte(`{"content":[{"type":"thinking","thinking":"key ` + testKey + `","signature":"EqQB"}]}`)})
	})
	var out bytes.Buffer
	st, err := Write(a, &out, Filter{Sessions: []string{sessA}, Identity: testConfig(t)})
	if err != nil {
		t.Fatal(err)
	}
	var lines []Line
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var line Line
		if err := json.Unmarshal([]byte(l), &line); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, line)
	}
	if len(lines) != 3 || lines[0].Cortex.Capture != "missing-response" || lines[1].Cortex.Capture != "undecodable" {
		t.Errorf("marks: %+v", lines)
	}
	if lines[2].Cortex.RedactedThinking == nil || lines[2].Cortex.RedactedThinking.Response != 1 || st.ThinkingRedacted != 1 {
		t.Errorf("thinking in a JSON response: %+v (stats %d)", lines[2].Cortex.RedactedThinking, st.ThinkingRedacted)
	}
	if strings.Contains(out.String(), testKey) {
		t.Errorf("leaked: %s", out.String())
	}
}

// A call's line carries its response record's seq; a call with no response record (aborted, or
// failed before one was recorded) has no responseSeq key at all, not a 0.
func TestWrite_ResponseSeq(t *testing.T) {
	a := withArchive(t, func(s *session.Store) {
		call(s, sessA, "r1", `{}`, `{}`)
		s.AppendCapture(sessA, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest, RequestID: "r2",
			HTTPPath: "/v1/messages", Inference: &pipeline.InferenceExtension{Model: "claude-x"}},
			&pipeline.RequestCapture{Forwarded: []byte(`{}`)})
	})
	var out bytes.Buffer
	if _, err := Write(a, &out, Filter{Sessions: []string{sessA}, Identity: testConfig(t)}); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("want 2 lines, got %d: %s", len(lines), out.String())
	}
	var answered, aborted struct {
		Cortex map[string]json.RawMessage `json:"cortex"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &answered); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &aborted); err != nil {
		t.Fatal(err)
	}
	if string(answered.Cortex["seq"]) != "1" || string(answered.Cortex["responseSeq"]) != "2" {
		t.Errorf("answered call: seq %s responseSeq %s, want 1 and 2", answered.Cortex["seq"], answered.Cortex["responseSeq"])
	}
	if v, ok := aborted.Cortex["responseSeq"]; ok || string(aborted.Cortex["seq"]) != "3" {
		t.Errorf("call with no response: seq %s, responseSeq %s present %v; want seq 3 and no responseSeq", aborted.Cortex["seq"], v, ok)
	}
}

// A line takes its response as toolpair pairs it, so its responseSeq is the callSeq its tool
// calls have: with a reused request id (each request keeps its own response), and with two
// response rows for one request (the first wins).
func TestWrite_ResponseIsToolpairs(t *testing.T) {
	t0 := time.Date(2026, 11, 25, 9, 0, 0, 0, time.UTC)
	tools := []pipeline.InferenceTool{{Name: "Read"}}
	ask := func(s *session.Store, sess, reqID string, sec int) {
		s.AppendCapture(sess, pipeline.SessionEvent{At: t0.Add(time.Duration(sec) * time.Second), Direction: model.Outbound,
			Phase: pipeline.SessionRequest, RequestID: reqID, HTTPPath: "/v1/messages",
			Inference: &pipeline.InferenceExtension{Model: "claude-x", AgentRole: model.AgentRoleMain, Tools: tools}},
			&pipeline.RequestCapture{Forwarded: []byte(`{}`)})
	}
	answer := func(s *session.Store, sess, reqID string, sec int, toolUse string) {
		inf := &pipeline.InferenceExtension{Model: "claude-x"}
		if toolUse != "" {
			inf.ToolCalls = []pipeline.InferenceToolCall{{ID: toolUse, Name: "Read"}}
		}
		s.AppendCapture(sess, pipeline.SessionEvent{At: t0.Add(time.Duration(sec) * time.Second), Direction: model.Outbound,
			Phase: pipeline.SessionResponse, RequestID: reqID, Inference: inf, Duration: time.Second},
			&pipeline.RequestCapture{Response: &pipeline.ResponseCapture{Status: 200, Body: []byte(`{}`)}})
	}
	a := withArchive(t, func(s *session.Store) {
		ask(s, sessA, "x", 0)          // seq 1
		answer(s, sessA, "x", 1, "t1") // seq 2, asks for t1
		ask(s, sessA, "x", 2)          // seq 3, the same request id again
		answer(s, sessA, "x", 3, "")   // seq 4
		ask(s, sessB, "y", 0)          // seq 1
		answer(s, sessB, "y", 1, "t2") // seq 2, asks for t2
		answer(s, sessB, "y", 2, "")   // seq 3, a second response row for the same request
		// Requests with no id (rows from before request ids, some imports): two in flight, then
		// their answers. Neither line can tell which answer is its own, so neither takes one.
		ask(s, sessC, "", 0)          // seq 1
		ask(s, sessC, "", 1)          // seq 2
		answer(s, sessC, "", 2, "t3") // seq 3
		answer(s, sessC, "", 3, "")   // seq 4
	})
	var out bytes.Buffer
	if _, err := Write(a, &out, Filter{Sessions: []string{sessA, sessB, sessC}, Identity: testConfig(t)}); err != nil {
		t.Fatal(err)
	}
	type got struct {
		seq, respSeq uint64
		tools        int
	}
	var lines []got
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var line Line
		if err := json.Unmarshal([]byte(l), &line); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, got{line.Cortex.Seq, line.Cortex.ResponseSeq, len(line.Cortex.ToolCalls)})
	}
	want := []got{{1, 2, 1}, {3, 4, 0}, {1, 2, 1}, {1, 0, 0}, {2, 0, 0}}
	if fmt.Sprint(lines) != fmt.Sprint(want) {
		t.Errorf("lines (seq, responseSeq, tool calls) = %v, want %v", lines, want)
	}
}

// No session named, and an unknown one, are errors before anything is written.
func TestWrite_Sessions(t *testing.T) {
	a := withArchive(t, func(s *session.Store) { call(s, sessA, "r1", `{}`, `{}`) })
	var out bytes.Buffer
	if _, err := Write(a, &out, Filter{}); err != ErrNoSessions || out.Len() != 0 {
		t.Errorf("no session: %v, %q", err, out.String())
	}
	if _, err := Write(a, &out, Filter{Sessions: []string{"nope"}}); err == nil || out.Len() != 0 {
		t.Errorf("unknown session: %v, %q", err, out.String())
	}
}

// The refusal of an unknown session fits what agentop reads of a 400 (512 bytes, as the session
// API sends it), however many sessions the archive holds, and still names the unknown id: a
// message past that is cut, and agentop then shows no ids at all (from the hostile review).
func TestUnknownSessionsError_FitsTheClientsRead(t *testing.T) {
	var known []string
	for i := range 40 {
		known = append(known, fmt.Sprintf("%08x-1b3d-4e5f-8a9b-0c1d2e3f4a5b", i))
	}
	msg := (&UnknownSessionsError{Requested: []string{"0a7c2f4e-typo"}, Known: known}).Error()
	b, _ := json.Marshal(msg)
	body := `{"error":` + string(b) + `}`
	if len(body) > 512 || !strings.Contains(msg, "0a7c2f4e-typo") || !strings.HasPrefix(msg, "contentexport: ") {
		t.Errorf("%d bytes: %s", len(body), body)
	}
}

// A tool's name in cortex.toolCalls is redacted as the body's copy of it is: an MCP server named
// for the user is not hidden in the response and kept in toolCalls (from the hostile review).
func TestWrite_ToolCallNamesAreRedacted(t *testing.T) {
	const tool = "mcp__bobsmith-notes__lookup"
	t0 := time.Date(2026, 11, 25, 9, 0, 0, 0, time.UTC)
	a := withArchive(t, func(s *session.Store) {
		s.AppendCapture(sessA, pipeline.SessionEvent{At: t0, Direction: model.Outbound, Phase: pipeline.SessionRequest,
			RequestID: "r1", HTTPPath: "/v1/messages", Inference: &pipeline.InferenceExtension{Model: "claude-x",
				AgentRole: model.AgentRoleMain, Tools: []pipeline.InferenceTool{{Name: tool}}}},
			&pipeline.RequestCapture{Forwarded: []byte(`{"messages":[]}`)})
		s.AppendCapture(sessA, pipeline.SessionEvent{At: t0.Add(time.Second), Direction: model.Outbound,
			Phase: pipeline.SessionResponse, RequestID: "r1", Duration: time.Second, Inference: &pipeline.InferenceExtension{
				Model: "claude-x", ToolCalls: []pipeline.InferenceToolCall{{ID: "t1", Name: tool}}}},
			&pipeline.RequestCapture{Response: &pipeline.ResponseCapture{Status: 200,
				Header: http.Header{"Content-Type": {"application/json"}},
				Body:   []byte(`{"content":[{"type":"tool_use","id":"t1","name":"` + tool + `","input":{}}]}`)}})
	})
	var out bytes.Buffer
	if _, err := Write(a, &out, Filter{Sessions: []string{sessA}, Identity: IdentityConfig{Users: []string{"bobsmith"}}}); err != nil {
		t.Fatal(err)
	}
	var line struct {
		Response struct {
			Content []struct{ Name string } `json:"content"`
		} `json:"response"`
		Cortex Cortex `json:"cortex"`
	}
	if err := json.Unmarshal(out.Bytes(), &line); err != nil {
		t.Fatal(err)
	}
	if len(line.Cortex.ToolCalls) != 1 || len(line.Response.Content) != 1 {
		t.Fatalf("want one tool call and one content block: %s", out.String())
	}
	if strings.Contains(out.String(), "bobsmith") || line.Cortex.ToolCalls[0].Tool != line.Response.Content[0].Name {
		t.Errorf("toolCalls tool %q, the body's %q: %s", line.Cortex.ToolCalls[0].Tool, line.Response.Content[0].Name, out.String())
	}
}
