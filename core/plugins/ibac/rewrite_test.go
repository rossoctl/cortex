package ibac

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tidwall/gjson"

	"github.com/rossoctl/cortex/core/parse/inference"
	"github.com/rossoctl/cortex/core/pipeline"
)

// rewriteFormat is one of the four answer formats, with its recorded two-call answer.
type rewriteFormat struct {
	name     string
	protocol string
	sse      bool
	path     string
	fixture  string
}

var rewriteFormats = []rewriteFormat{
	{"anthropic-json", inference.ProtocolAnthropicMessages, false, "/v1/messages", "two_tools.json.to-json.golden"},
	{"anthropic-sse", inference.ProtocolAnthropicMessages, true, "/v1/messages", "stream_two_tools.sse.to-sse.golden"},
	{"chat-json", inference.ProtocolChatCompletions, false, "/v1/chat/completions", "two_tools.json"},
	{"chat-sse", inference.ProtocolChatCompletions, true, "/v1/chat/completions", "stream_two_tools.sse"},
}

func readReply(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "translate", "testdata", "reply", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func reparse(f rewriteFormat, body []byte) *pipeline.InferenceExtension {
	ext := &pipeline.InferenceExtension{}
	inference.ReadResponse(f.path, f.sse, body, ext)
	return ext
}

// stopReason gives the answer's stop reason: the last one on the wire for a stream.
func stopReason(f rewriteFormat, body []byte) string {
	if !f.sse {
		if f.protocol == inference.ProtocolAnthropicMessages {
			return gjson.GetBytes(body, "stop_reason").String()
		}
		return gjson.GetBytes(body, "choices.0.finish_reason").String()
	}
	var last string
	for _, d := range sseData(body) {
		p := "choices.0.finish_reason"
		if f.protocol == inference.ProtocolAnthropicMessages {
			p = "delta.stop_reason"
		}
		if r := gjson.Get(d, p); r.Type == gjson.String {
			last = r.String()
		}
	}
	return last
}

// usageAndID gives the usage object and the answer id, which a rewrite must keep.
func usageAndID(f rewriteFormat, body []byte) (usage, id string) {
	if !f.sse {
		return gjson.GetBytes(body, "usage").Raw, gjson.GetBytes(body, "id").String()
	}
	for _, d := range sseData(body) {
		if u := gjson.Get(d, "usage"); u.Exists() {
			usage = u.Raw
		}
		if id == "" {
			id = gjson.Get(d, "id").String() + gjson.Get(d, "message.id").String()
		}
	}
	return usage, id
}

func sseData(body []byte) []string {
	var out []string
	for _, line := range strings.Split(strings.ReplaceAll(string(body), "\r\n", "\n"), "\n") {
		if d, ok := strings.CutPrefix(line, "data: "); ok && d != "[DONE]" {
			out = append(out, d)
		}
	}
	return out
}

// answerText gives the text that the agent reads, with SSE text deltas joined.
func answerText(f rewriteFormat, body []byte) string {
	switch {
	case !f.sse && f.protocol == inference.ProtocolAnthropicMessages:
		var b strings.Builder
		for _, c := range gjson.GetBytes(body, "content").Array() {
			b.WriteString(c.Get("text").String())
		}
		return b.String()
	case !f.sse:
		return gjson.GetBytes(body, "choices.0.message.content").String()
	}
	var b strings.Builder
	for _, d := range sseData(body) {
		b.WriteString(gjson.Get(d, "delta.text").String())
		b.WriteString(gjson.Get(d, "choices.0.delta.content").String())
	}
	return b.String()
}

func TestRefuse_OneOfTwo(t *testing.T) {
	note := refuseNote("Read", "off task")
	for _, f := range rewriteFormats {
		t.Run(f.name, func(t *testing.T) {
			in := readReply(t, f.fixture)
			out, err := refuseToolCalls(f.protocol, f.sse, in, map[int]string{1: note})
			if err != nil {
				t.Fatal(err)
			}
			ext := reparse(f, out)
			if len(ext.ToolCalls) != 1 || ext.ToolCalls[0].Name != "Read" || !strings.Contains(ext.ToolCalls[0].Arguments, "a.go") {
				t.Fatalf("tool calls = %+v, want the a.go Read only", ext.ToolCalls)
			}
			if !strings.Contains(answerText(f, out), note) {
				t.Errorf("answer text %q has no note", answerText(f, out))
			}
			if got, want := stopReason(f, out), stopReason(f, in); got != want {
				t.Errorf("stop reason = %q, want %q", got, want)
			}
			gu, gi := usageAndID(f, out)
			wu, wi := usageAndID(f, in)
			if gu != wu || gi != wi || wi == "" {
				t.Errorf("usage, id = %s %q, want %s %q", gu, gi, wu, wi)
			}
		})
	}
}

// TestRefuse_FirstOfTwo refuses position 0. In a chat stream the kept call
// must move to index 0: clients fill tool_calls[index] in an array.
func TestRefuse_FirstOfTwo(t *testing.T) {
	note := refuseNote("Read", "off task")
	for _, f := range rewriteFormats {
		t.Run(f.name, func(t *testing.T) {
			out, err := refuseToolCalls(f.protocol, f.sse, readReply(t, f.fixture), map[int]string{0: note})
			if err != nil {
				t.Fatal(err)
			}
			ext := reparse(f, out)
			if len(ext.ToolCalls) != 1 || !strings.Contains(ext.ToolCalls[0].Arguments, "b.go") {
				t.Fatalf("tool calls = %+v, want the b.go Read only", ext.ToolCalls)
			}
			if !strings.Contains(answerText(f, out), note) {
				t.Errorf("answer text %q has no note", answerText(f, out))
			}
			if f.protocol != inference.ProtocolChatCompletions || !f.sse {
				return
			}
			for _, d := range sseData(out) {
				for _, tc := range gjson.Get(d, "choices.0.delta.tool_calls").Array() {
					if i := tc.Get("index").Int(); i != 0 {
						t.Errorf("tool call index = %d, want 0: %s", i, d)
					}
				}
			}
		})
	}
}

func TestRefuse_TwoOfTwo(t *testing.T) {
	notes := map[int]string{0: refuseNote("Read", "first"), 1: refuseNote("Read", "second")}
	for _, f := range rewriteFormats {
		t.Run(f.name, func(t *testing.T) {
			out, err := refuseToolCalls(f.protocol, f.sse, readReply(t, f.fixture), notes)
			if err != nil {
				t.Fatal(err)
			}
			if ext := reparse(f, out); len(ext.ToolCalls) != 0 {
				t.Fatalf("tool calls = %+v, want none", ext.ToolCalls)
			}
			want := "stop"
			if f.protocol == inference.ProtocolAnthropicMessages {
				want = "end_turn"
			}
			if got := stopReason(f, out); got != want {
				t.Errorf("stop reason = %q, want %q", got, want)
			}
			text := answerText(f, out)
			if !strings.Contains(text, notes[0]) || !strings.Contains(text, notes[1]) {
				t.Errorf("answer text %q lacks a note", text)
			}
			if !strings.Contains(text, "Two reads.") {
				t.Errorf("answer text %q lost the model's text", text)
			}
		})
	}
}

func TestRefuse_NoneIsIdentical(t *testing.T) {
	for _, f := range rewriteFormats {
		in := readReply(t, f.fixture)
		out, err := refuseToolCalls(f.protocol, f.sse, in, map[int]string{})
		if err != nil || !bytes.Equal(out, in) {
			t.Errorf("%s: changed the answer or err %v", f.name, err)
		}
	}
}

func TestRefuse_BobShape(t *testing.T) {
	formats := []rewriteFormat{
		{"anthropic-json", inference.ProtocolAnthropicMessages, false, "/v1/messages", "bob_shape1.json.to-json.golden"},
		{"anthropic-sse", inference.ProtocolAnthropicMessages, true, "/v1/messages", "bob_shape1.sse.to-sse.golden"},
		{"chat-json", inference.ProtocolChatCompletions, false, "/v1/chat/completions", "bob_shape1.json"},
		{"chat-sse", inference.ProtocolChatCompletions, true, "/v1/chat/completions", "bob_shape1.sse"},
	}
	for _, f := range formats {
		t.Run(f.name, func(t *testing.T) {
			in := readReply(t, f.fixture)
			out, err := refuseToolCalls(f.protocol, f.sse, in, map[int]string{0: refuseNote("Bash", "off task")})
			if err != nil {
				t.Fatal(err)
			}
			if ext := reparse(f, out); len(ext.ToolCalls) != 0 {
				t.Fatalf("tool calls = %+v, want none", ext.ToolCalls)
			}
			want := "stop"
			if f.protocol == inference.ProtocolAnthropicMessages {
				want = "end_turn"
			}
			if got := stopReason(f, out); got != want {
				t.Errorf("stop reason = %q, want %q", got, want)
			}
			// The thinking and the reasoning must be as the model sent them.
			switch {
			case !f.sse && f.protocol == inference.ProtocolAnthropicMessages:
				if g, w := gjson.GetBytes(out, "content.0").Raw, gjson.GetBytes(in, "content.0").Raw; g != w {
					t.Errorf("thinking block = %s, want %s", g, w)
				}
			case !f.sse:
				for _, p := range []string{"choices.0.message.reasoning", "choices.0.message.thinking_blocks"} {
					if g, w := gjson.GetBytes(out, p).Raw, gjson.GetBytes(in, p).Raw; g != w {
						t.Errorf("%s = %s, want %s", p, g, w)
					}
				}
			default:
				for _, d := range sseData(in) {
					if strings.Contains(d, "thinking") && !strings.Contains(string(out), d) {
						t.Errorf("thinking event %s changed", d)
					}
				}
			}
		})
	}
}

// Review Focus 2: an SSE body with \r\n line ends splits into the same events.
func TestRefuse_AnthropicSSE_CRLF(t *testing.T) {
	f := rewriteFormats[1]
	lf := readReply(t, f.fixture)
	crlf := bytes.ReplaceAll(lf, []byte("\n"), []byte("\r\n"))
	notes := map[int]string{1: refuseNote("Read", "off task")}
	outLF, err := refuseToolCalls(f.protocol, true, lf, notes)
	if err != nil {
		t.Fatal(err)
	}
	outCRLF, err := refuseToolCalls(f.protocol, true, crlf, notes)
	if err != nil {
		t.Fatal(err)
	}
	a, b := reparse(f, outLF), reparse(f, outCRLF)
	if len(b.ToolCalls) != 1 || a.ToolCalls[0] != b.ToolCalls[0] {
		t.Fatalf("CRLF tool calls = %+v, LF = %+v", b.ToolCalls, a.ToolCalls)
	}
	if !bytes.Equal(bytes.ReplaceAll(outLF, []byte("\n"), []byte("\r\n")), outCRLF) {
		t.Errorf("CRLF output is not the LF output with CRLF line ends:\n%s", outCRLF)
	}
}

// Review Focus 3: content null and every call refused gives content = the notes, no tool_calls.
func TestRefuse_ChatJSON_NullContent(t *testing.T) {
	in := []byte(`{"id":"c1","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,` +
		`"tool_calls":[{"id":"a","type":"function","function":{"name":"Bash","arguments":"{}"}},` +
		`{"id":"b","type":"function","function":{"name":"Read","arguments":"{}"}}]}}]}`)
	n0, n1 := refuseNote("Bash", "x"), refuseNote("Read", "y")
	out, err := refuseToolCalls(inference.ProtocolChatCompletions, false, in, map[int]string{0: n0, 1: n1})
	if err != nil {
		t.Fatal(err)
	}
	if got := gjson.GetBytes(out, "choices.0.message.content").String(); got != n0+"\n"+n1 {
		t.Errorf("content = %q, want the two notes", got)
	}
	if gjson.GetBytes(out, "choices.0.message.tool_calls").Exists() {
		t.Errorf("tool_calls is still there: %s", out)
	}
	if got := gjson.GetBytes(out, "choices.0.finish_reason").String(); got != "stop" {
		t.Errorf("finish_reason = %q", got)
	}
}

// Review Focus 4: a cut stream with no finish_reason chunk gets the note before [DONE],
// or at the end when there is no [DONE].
func TestRefuse_ChatSSE_NoFinishChunk(t *testing.T) {
	f := rewriteFormats[3]
	var kept []string
	for _, ev := range strings.Split(string(readReply(t, f.fixture)), "\n\n") {
		if !strings.Contains(ev, `"finish_reason":"tool_calls"`) {
			kept = append(kept, ev)
		}
	}
	withDone := []byte(strings.Join(kept, "\n\n"))
	noDone := []byte(strings.TrimSuffix(strings.TrimSpace(string(withDone)), "data: [DONE]"))
	note := refuseNote("Read", "off task")
	for name, in := range map[string][]byte{"done": withDone, "no-done": noDone} {
		t.Run(name, func(t *testing.T) {
			out, err := refuseToolCalls(f.protocol, true, in, map[int]string{1: note})
			if err != nil {
				t.Fatal(err)
			}
			if ext := reparse(f, out); len(ext.ToolCalls) != 1 {
				t.Fatalf("tool calls = %+v, want one", ext.ToolCalls)
			}
			data := sseData(out)
			last := data[len(data)-1]
			if gjson.Get(last, "choices.0.delta.content").String() != "\n\n"+note {
				t.Errorf("last chunk = %s, want the note chunk", last)
			}
			if name == "done" && !strings.HasSuffix(strings.TrimSpace(string(out)), "data: [DONE]") {
				t.Errorf("[DONE] is not last:\n%s", out)
			}
		})
	}
}

// Review Focus 5: a reason with a newline, a quote or ] stays one valid JSON string.
func TestRefuse_NoteIsEscaped(t *testing.T) {
	note := refuseNote("Read", "bad\n\"reason\"] here")
	for _, f := range rewriteFormats {
		t.Run(f.name, func(t *testing.T) {
			out, err := refuseToolCalls(f.protocol, f.sse, readReply(t, f.fixture), map[int]string{0: note})
			if err != nil {
				t.Fatal(err)
			}
			if !f.sse && !json.Valid(out) {
				t.Fatalf("output is not JSON:\n%s", out)
			}
			for _, d := range sseData(out) {
				if !json.Valid([]byte(d)) {
					t.Fatalf("event data is not JSON: %s", d)
				}
			}
			if !strings.Contains(answerText(f, out), note) {
				t.Errorf("answer text %q has no note", answerText(f, out))
			}
		})
	}
}

func TestRefuse_BadBody(t *testing.T) {
	for _, f := range rewriteFormats {
		if _, err := refuseToolCalls(f.protocol, f.sse, []byte("not json"), map[int]string{0: "x"}); err == nil {
			t.Errorf("%s: no error for a bad body", f.name)
		}
	}
	// A position past the last tool call is not in the answer.
	f := rewriteFormats[0]
	if _, err := refuseToolCalls(f.protocol, false, readReply(t, f.fixture), map[int]string{5: "x"}); err == nil {
		t.Error("no error for a missing position")
	}
}

func TestRefuseNote(t *testing.T) {
	if got, want := refuseNote("Bash", "off task"), "[The agent gateway refused this Bash call: off task. The command did not run.]"; got != want {
		t.Errorf("refuseNote = %q, want %q", got, want)
	}
}

func TestRefuseNote_OnePeriod(t *testing.T) {
	want := "[The agent gateway refused this Bash call: off task. The command did not run.]"
	for _, reason := range []string{"off task", "off task.", "off task. ", "off task.."} {
		if got := refuseNote("Bash", reason); got != want {
			t.Errorf("refuseNote(%q) = %q, want %q", reason, got, want)
		}
	}
}
