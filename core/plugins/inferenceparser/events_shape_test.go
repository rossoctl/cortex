package inferenceparser

import (
	"strings"
	"testing"
)

// TestMessageShapeFacts_WorkedExample is the spec's own example (docs/events/events.md §6.5,
// "Message shape", lines 335-358 of the accountant repo's events.md): 5 messages -- a user
// text+image, an assistant thinking+text+2 tool_use, a user 2-tool_result, an assistant text,
// and a final user text (given as a string, Anthropic's shorthand for a single text block). The
// expected counts below are copied from that example's own numbers, verified by hand against it.
func TestMessageShapeFacts_WorkedExample(t *testing.T) {
	sig := strings.Repeat("s", 1200)        // opaque_bytes: the thinking signature, 1,200 bytes.
	readResult := strings.Repeat("r", 4800) // a string tool_result counts its own decoded length,
	bashResult := strings.Repeat("b", 600)  // not the JSON-wire length with surrounding quotes.

	body := []byte(`{"messages":[
		{"role":"user","content":[
			{"type":"text","text":"fix the bug"},
			{"type":"image","source":{"type":"base64","media_type":"image/png","data":"zz"}}
		]},
		{"role":"assistant","content":[
			{"type":"thinking","thinking":"...","signature":"` + sig + `"},
			{"type":"text","text":"ok"},
			{"type":"tool_use","id":"1","name":"Read","input":{}},
			{"type":"tool_use","id":"2","name":"Bash","input":{}}
		]},
		{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"1","content":"` + readResult + `"},
			{"type":"tool_result","tool_use_id":"2","content":"` + bashResult + `"}
		]},
		{"role":"assistant","content":[{"type":"text","text":"done"}]},
		{"role":"user","content":"thanks"}
	]}`)

	s := messageShapeFacts(body, "messages")
	if !s.Parsed {
		t.Fatal("Parsed = false, want true")
	}
	cases := []struct {
		name      string
		got, want int
	}{
		{"UserMessages", s.UserMessages, 3},           // messages 1, 3, 5
		{"AssistantMessages", s.AssistantMessages, 2}, // messages 2, 4
		{"TextBlocks", s.TextBlocks, 4},               // one each in messages 1, 2, 4, 5
		{"ThinkingBlocks", s.ThinkingBlocks, 1},       // message 2
		{"ToolUseBlocks", s.ToolUseBlocks, 2},         // message 2
		{"ToolResultBlocks", s.ToolResultBlocks, 2},   // message 3
		{"ImageBase64", s.ImageBase64, 1},             // message 1
		{"ToolResultBytes", s.ToolResultBytes, 5400},  // 4,800 + 600
		{"ToolResultMaxBytes", s.ToolResultMaxBytes, 4800},
		{"OpaqueBytes", s.OpaqueBytes, 1200},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, c.got, c.want)
		}
	}
}

// TestMessageShapeFacts_DocumentAndImageSources exercises every source.type this change
// classifies for an image or a document block, plus redacted_thinking's opaque_bytes.
func TestMessageShapeFacts_DocumentAndImageSources(t *testing.T) {
	body := []byte(`{"messages":[
		{"role":"user","content":[
			{"type":"document","source":{"type":"base64","data":"x"}},
			{"type":"document","source":{"type":"url","url":"https://example.com/a.pdf"}},
			{"type":"document","source":{"type":"file","file_id":"f1"}},
			{"type":"document","source":{"type":"text","data":"plain text doc"}},
			{"type":"image","source":{"type":"url","url":"https://example.com/b.png"}},
			{"type":"image","source":{"type":"file","file_id":"f2"}},
			{"type":"redacted_thinking","data":"0123456789"}
		]}
	]}`)

	s := messageShapeFacts(body, "messages")
	if !s.Parsed {
		t.Fatal("Parsed = false, want true")
	}
	if s.DocumentBase64 != 1 || s.DocumentURL != 1 || s.DocumentFile != 1 || s.DocumentText != 1 {
		t.Errorf("document sources = %+v, want one of each", s)
	}
	if s.ImageURL != 1 || s.ImageFile != 1 || s.ImageBase64 != 0 {
		t.Errorf("image sources = base64:%d url:%d file:%d, want 0,1,1", s.ImageBase64, s.ImageURL, s.ImageFile)
	}
	if s.OpaqueBytes != 10 {
		t.Errorf("OpaqueBytes (redacted_thinking.data) = %d, want 10", s.OpaqueBytes)
	}
}

// TestMessageShapeFacts_AbsentCases covers the places this function must give the zero value
// (Parsed false, §7 E4 "absent is unknown"), not a guess: a dialect this change does not yet
// classify, and a body with nothing to read.
func TestMessageShapeFacts_AbsentCases(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":"hi"}]}`)

	// "chat" (OpenAI Chat Completions) and "responses" (OpenAI Responses) are a documented gap
	// (events_shape.go's own doc comment): only "messages" (Anthropic) is classified in this
	// change.
	if got := messageShapeFacts(body, "chat"); got.Parsed {
		t.Error("dialect chat: Parsed = true, want false (not yet implemented)")
	}
	if got := messageShapeFacts(body, "responses"); got.Parsed {
		t.Error("dialect responses: Parsed = true, want false (not yet implemented)")
	}
	if got := messageShapeFacts(nil, "messages"); got.Parsed {
		t.Error("nil body: Parsed = true, want false")
	}
	if got := messageShapeFacts([]byte(`{"no_messages_here":true}`), "messages"); got.Parsed {
		t.Error("body with no messages array: Parsed = true, want false")
	}
}

// TestToolResultBytes_StringVsStructured pins toolResultBytes's own contract (review finding: it
// used to count a string payload's JSON-wire length, quotes included, 2 bytes too many -- a
// structured payload has no decoded string to fall back to, so it alone uses the wire length).
func TestToolResultBytes_StringVsStructured(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":[
		{"type":"tool_result","tool_use_id":"1","content":"12345"},
		{"type":"tool_result","tool_use_id":"2","content":[{"type":"text","text":"ab"}]}
	]}]}`)
	s := messageShapeFacts(body, "messages")
	// "12345" (5 decoded chars) + the structured block's own JSON bytes
	// (`[{"type":"text","text":"ab"}]`, 29 bytes) = 34.
	if want := 34; s.ToolResultBytes != want {
		t.Errorf("ToolResultBytes = %d, want %d", s.ToolResultBytes, want)
	}
	if want := 29; s.ToolResultMaxBytes != want {
		t.Errorf("ToolResultMaxBytes = %d, want %d (the structured block, not the 5-byte string one)", s.ToolResultMaxBytes, want)
	}
}
