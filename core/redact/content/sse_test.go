package content

import (
	"bytes"
	"encoding/json"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

// mustMarshal is json.Marshal for test data that always encodes.
func mustMarshal(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// anthropicStream is a Messages API stream with one text block per element of blocks, each sent
// as the given deltas, framed as the API frames it.
func anthropicStream(blocks ...[]string) string {
	var b strings.Builder
	ev := func(name string, data any) {
		b.WriteString("event: " + name + "\ndata: " + mustMarshal(data) + "\n\n")
	}
	ev("message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_1", "role": "assistant", "content": []any{}}})
	for i, deltas := range blocks {
		ev("content_block_start", map[string]any{"type": "content_block_start", "index": i, "content_block": map[string]any{"type": "text", "text": ""}})
		for _, d := range deltas {
			ev("content_block_delta", map[string]any{"type": "content_block_delta", "index": i, "delta": map[string]any{"type": "text_delta", "text": d}})
		}
		ev("content_block_stop", map[string]any{"type": "content_block_stop", "index": i})
	}
	ev("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn"}})
	ev("message_stop", map[string]any{"type": "message_stop"})
	return b.String()
}

// dataLines returns the stream's data lines.
func dataLines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.HasPrefix(l, "data: ") {
			out = append(out, strings.TrimPrefix(strings.TrimSuffix(l, "\r"), "data: "))
		}
	}
	return out
}

// anthropicTexts reassembles an Anthropic stream's text blocks independently of the code under
// test: index -> joined text, and the deltas' texts in order.
func anthropicTexts(t *testing.T, s string) (map[int]string, []string) {
	t.Helper()
	blocks, deltas := map[int]string{}, []string(nil)
	for _, d := range dataLines(s) {
		var ev struct {
			Type  string `json:"type"`
			Index int    `json:"index"`
			Delta struct {
				Type, Text, Thinking string
				PartialJSON          string `json:"partial_json"`
			} `json:"delta"`
		}
		if err := json.Unmarshal([]byte(d), &ev); err != nil {
			t.Fatalf("a data line is not JSON: %q", d)
		}
		if ev.Type == "content_block_delta" {
			txt := ev.Delta.Text + ev.Delta.Thinking + ev.Delta.PartialJSON
			blocks[ev.Index] += txt
			deltas = append(deltas, txt)
		}
	}
	return blocks, deltas
}

func redactSSE(s string) (string, SSEStats) {
	out, st := New().SSE([]byte(s))
	return string(out), st
}

// A stream with no secret comes back as the same slice.
func TestSSE_UnchangedIsByteIdentical(t *testing.T) {
	for _, in := range []string{
		anthropicStream([]string{"Hello", ", world. ", "The answer is 4."}),
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n",
		": a comment\nevent: ping\ndata: {\"type\":\"ping\"}\n\n",
	} {
		b := []byte(in)
		out, st := New().SSE(b)
		if !bytes.Equal(out, b) || len(st.Redacted) != 0 || &out[0] != &b[0] {
			t.Errorf("changed or copied: %q (%+v)", out, st)
		}
	}
}

// A secret split across 2 to N deltas of one block is found. The marker goes into the first
// delta it touches, the rest of the secret leaves the later deltas, the event count and every
// event's framing stay, and each data line is still valid JSON.
func TestSSE_SecretSplitAcrossDeltas(t *testing.T) {
	key := fakes()["anthropic"]
	text := "my key is " + key + " - keep it safe"
	ks := strings.Index(text, key)
	for cut := ks + 1; cut < ks+len(key); cut++ { // every 2-way split inside the key
		checkSplit(t, text, []int{cut}, key)
	}
	rng := rand.New(rand.NewPCG(3, 4))
	for range 300 { // random splits into up to 12 deltas
		n := 1 + rng.IntN(11)
		cuts := make([]int, n)
		for i := range cuts {
			cuts[i] = 1 + rng.IntN(len(text)-1)
		}
		checkSplit(t, text, cuts, key)
	}
}

func checkSplit(t *testing.T, text string, cuts []int, secret string) {
	t.Helper()
	deltas := splitAt(text, cuts)
	in := anthropicStream(deltas)
	out, st := redactSSE(in)
	if len(dataLines(out)) != len(dataLines(in)) || strings.Count(out, "\n\n") != strings.Count(in, "\n\n") {
		t.Fatalf("event count changed for %q", deltas)
	}
	blocks, outDeltas := anthropicTexts(t, out)
	want := Apply(text, New().Find(text, Context{}))
	if blocks[0] != want || strings.Contains(out, secret[8:]) || st.Redacted[catAPIKey] != 1 {
		t.Fatalf("deltas %q: block = %q, want %q", deltas, blocks[0], want)
	}
	if len(outDeltas) != len(deltas) {
		t.Fatalf("delta count changed: %d, want %d", len(outDeltas), len(deltas))
	}
	// The marker is in the first delta the secret touches.
	start, pos := strings.Index(text, secret), 0
	for i, d := range deltas {
		if start >= pos && start < pos+len(d) || start < pos && i == 0 {
			if !strings.Contains(outDeltas[i], "[REDACTED:") {
				t.Fatalf("deltas %q: the marker is not in delta %d: %q", deltas, i, outDeltas)
			}
			break
		}
		pos += len(d)
	}
}

// splitAt cuts s at the given positions (sorted, duplicates dropped), each moved back to the start
// of a character: a stream never splits one, since each delta is a valid JSON string.
func splitAt(s string, cuts []int) []string {
	seen := map[int]bool{}
	var cs []int
	for _, c := range cuts {
		for c > 0 && c < len(s) && s[c]&0xC0 == 0x80 {
			c--
		}
		if c > 0 && c < len(s) && !seen[c] {
			seen[c] = true
			cs = append(cs, c)
		}
	}
	for i := range cs { // insertion sort: few cuts
		for j := i; j > 0 && cs[j] < cs[j-1]; j-- {
			cs[j], cs[j-1] = cs[j-1], cs[j]
		}
	}
	var out []string
	prev := 0
	for _, c := range cs {
		out = append(out, s[prev:c])
		prev = c
	}
	return append(out, s[prev:])
}

// Two blocks are never joined: half a key at the end of one and half at the start of the next is
// no secret in either, and the stream is unchanged.
func TestSSE_BlocksAreNotJoined(t *testing.T) {
	key := fakes()["anthropic"]
	in := anthropicStream([]string{"part one " + key[:20]}, []string{key[20:] + " part two"})
	if out, st := redactSSE(in); out != in || len(st.Redacted) != 0 || st.Blocks != 2 {
		t.Errorf("changed: %q (%+v)", out, st)
	}
}

// A thinking block is reassembled like text; when it is redacted it is counted, since its
// signature no longer matches, and the signature event is kept byte for byte.
func TestSSE_Thinking(t *testing.T) {
	key := fakes()["github"]
	sig := `data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"EqQBCgIYAhIM` + strings.Repeat("Q", 80) + `"}}`
	in := "event: content_block_start\n" +
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"The user's token is ` + key[:12] + `"}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"` + key[12:] + `, I won't repeat it."}}` + "\n\n" +
		"event: content_block_delta\n" + sig + "\n\n"
	out, st := redactSSE(in)
	if strings.Contains(out, key[12:]) || st.ThinkingRedacted != 1 || !strings.Contains(out, sig+"\n\n") {
		t.Errorf("out = %q (%+v)", out, st)
	}
	for _, d := range dataLines(out) {
		mustBeJSON(t, "a data line", d)
	}
}

// A tool call's arguments, streamed as partial JSON, are redacted as JSON once whole: the key is
// context, and each piece stays a valid JSON string.
func TestSSE_ToolArguments(t *testing.T) {
	pw := fakePassword() + "x"
	args := `{"user":"bob","password":"` + pw + `"}`
	var b strings.Builder
	b.WriteString("event: content_block_start\ndata: " + mustMarshal(map[string]any{"type": "content_block_start", "index": 1,
		"content_block": map[string]any{"type": "tool_use", "id": "toolu_01", "name": "login", "input": map[string]any{}}}) + "\n\n")
	for _, p := range splitAt(args, []int{5, 17, 27, 31}) {
		b.WriteString("event: content_block_delta\ndata: " + mustMarshal(map[string]any{"type": "content_block_delta", "index": 1,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": p}}) + "\n\n")
	}
	out, st := redactSSE(b.String())
	blocks, _ := anthropicTexts(t, out)
	if blocks[1] != `{"user":"bob","password":"[REDACTED:password]"}` || st.Redacted[catPassword] != 1 {
		t.Errorf("arguments = %q (%+v)", blocks[1], st)
	}
}

// OpenAI chat completions: each choice's content, and each tool call's arguments, are blocks of
// their own.
func TestSSE_OpenAIChat(t *testing.T) {
	key := fakes()["openai"]
	chunk := func(choice int, delta map[string]any) string {
		return "data: " + mustMarshal(map[string]any{"id": "c1", "object": "chat.completion.chunk",
			"choices": []any{map[string]any{"index": choice, "delta": delta}}}) + "\n\n"
	}
	in := chunk(0, map[string]any{"role": "assistant"}) +
		chunk(0, map[string]any{"content": "key: " + key[:9]}) +
		chunk(1, map[string]any{"content": key[9:]}) + // another choice: not joined with choice 0
		chunk(0, map[string]any{"content": key[9:] + " done"}) +
		chunk(0, map[string]any{"tool_calls": []any{map[string]any{"index": 0, "function": map[string]any{"arguments": `{"api_key":"` + key[:10]}}}}) +
		chunk(0, map[string]any{"tool_calls": []any{map[string]any{"index": 0, "function": map[string]any{"arguments": key[10:] + `"}`}}}}) +
		"data: [DONE]\n\n"
	out, st := redactSSE(in)
	if strings.Contains(out, key[9:]+" done") || st.Redacted[catAPIKey]+st.Redacted[catSecretValue] < 2 {
		t.Errorf("not redacted: %q (%+v)", out, st)
	}
	if !strings.Contains(out, `"content":"`+key[9:]+`"`) {
		t.Errorf("choice 1 was joined with choice 0: %q", out)
	}
	for _, d := range dataLines(out) {
		if d != "[DONE]" {
			mustBeJSON(t, "a chunk", d)
		}
	}
	if len(dataLines(out)) != len(dataLines(in)) {
		t.Errorf("chunk count changed")
	}
}

// The Responses API: output text and function-call arguments deltas, by item.
func TestSSE_Responses(t *testing.T) {
	key := fakes()["anthropic"]
	ev := func(typ string, extra map[string]any) string {
		m := map[string]any{"type": typ}
		for k, v := range extra {
			m[k] = v
		}
		return "event: " + typ + "\ndata: " + mustMarshal(m) + "\n\n"
	}
	in := ev("response.output_text.delta", map[string]any{"item_id": "msg_1", "output_index": 0, "content_index": 0, "delta": "the key " + key[:15]}) +
		ev("response.output_text.delta", map[string]any{"item_id": "msg_1", "output_index": 0, "content_index": 0, "delta": key[15:] + "."}) +
		ev("response.output_text.done", map[string]any{"item_id": "msg_1", "output_index": 0, "content_index": 0, "text": "the key " + key + "."})
	out, st := redactSSE(in)
	if strings.Contains(out, key[15:]) || st.Redacted[catAPIKey] != 2 {
		t.Errorf("out = %q (%+v)", out, st)
	}
}

// Other events go through the JSON layer on their own; a body with no data line is text; a data
// line that is not JSON is redacted as text and counted.
func TestSSE_OtherEventsAndMalformed(t *testing.T) {
	key := fakes()["anthropic"]
	out, _ := redactSSE("event: error\ndata: {\"type\":\"error\",\"error\":{\"message\":\"bad key " + key + "\"}}\n\n")
	if strings.Contains(out, key) {
		t.Errorf("error event: %q", out)
	}
	out, st := redactSSE("no events here, key " + key)
	if !st.Text || strings.Contains(out, key) {
		t.Errorf("not SSE: %q (%+v)", out, st)
	}
	out, st = redactSSE("data: not json " + key + "\n\n")
	if st.Unassembled != 1 || strings.Contains(out, key) {
		t.Errorf("non-JSON data: %q (%+v)", out, st)
	}
}

// The reassembled fields are not the only text in a data line: every other string of a delta
// line (a gateway's copy of the text, logprobs tokens, a duplicate key, a field of an unexpected
// type, a key that looks like a path) is redacted too, as the JSON layer would.
func TestSSE_OtherFieldsOfDeltaLines(t *testing.T) {
	key := fakes()["anthropic"]
	for name, in := range map[string]string{
		"reasoning_details": `{"choices":[{"index":0,"delta":{"content":"","reasoning":"k ` + key + ` ok","reasoning_details":[{"type":"reasoning.text","text":"k ` + key + ` ok"}]}}]}`,
		"thinking_blocks":   `{"choices":[{"index":0,"delta":{"reasoning_content":"k ` + key + `","thinking_blocks":[{"type":"thinking","thinking":"k ` + key + `"}]}}]}`,
		"logprobs":          `{"choices":[{"index":0,"delta":{"content":"` + key + `"},"logprobs":{"content":[{"token":"` + key + `","bytes":[1]}]}}]}`,
		"refusal":           `{"choices":[{"index":0,"delta":{"content":"x","refusal":"no: ` + key + `"}}]}`,
		"duplicate key":     `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"` + key + `","text":"hi"}}`,
		"unexpected type":   `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":["` + key + `"]}}`,
		"responses object":  `{"type":"response.output_text.delta","item_id":"m","delta":{"text":"` + key + `"}}`,
		"citation":          `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"","citations":[{"cited_text":"` + key + `"}]}}`,
	} {
		out, _ := redactSSE("data: " + in + "\n\n")
		if strings.Contains(out, key) {
			t.Errorf("%s: leaked: %q", name, out)
		}
		mustBeJSON(t, name, dataLines(out)[0])
	}
	// A key that looks like a path is not taken for the path.
	k1, k2 := key[:20], key[20:]
	in := `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x ` + k1 + `"},"delta.text":"y"}` + "\n\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"` + k2 + ` z"}}` + "\n\n"
	if out, _ := redactSSE(in); strings.Contains(out, k2) || strings.Contains(out, k1) {
		t.Errorf("a path-like key: %q", out)
	}
}

// Lines that are not data lines are redacted as text: a comment, an event or id line, trailing
// text a gateway appends. A UTF-8 byte order mark before the first line does not hide it.
func TestSSE_OtherLines(t *testing.T) {
	key := fakes()["anthropic"]
	for _, in := range []string{
		": " + key + "\ndata: {\"type\":\"ping\"}\n\n",
		"event: " + key + "\ndata: {\"type\":\"ping\"}\n\n",
		"id: " + key + "\ndata: {\"type\":\"ping\"}\n\n",
		"data: {\"type\":\"ping\"}\n\nupstream error: bad key " + key + "\n",
	} {
		if out, _ := redactSSE(in); strings.Contains(out, key) {
			t.Errorf("leaked: %q", out)
		}
	}
	bom := string([]byte{0xef, 0xbb, 0xbf})
	in := bom + anthropicStream([]string{"key " + key[:15], key[15:]})
	if out, _ := redactSSE(in); strings.Contains(out, key[15:]) || !strings.HasPrefix(out, bom) {
		t.Errorf("after a BOM: %q", out)
	}
}

// reasoning_content and reasoning are separate blocks: a provider can send both, each a copy.
func TestSSE_ReasoningFieldsAreSeparate(t *testing.T) {
	key := fakes()["anthropic"]
	chunk := func(x string) string {
		return "data: " + mustMarshal(map[string]any{"id": "c", "choices": []any{map[string]any{"index": 0,
			"delta": map[string]any{"reasoning_content": x, "reasoning": x}}}}) + "\n\n"
	}
	out, st := redactSSE(chunk("token "+key[:26]) + chunk(key[26:]+" end"))
	if strings.Contains(out, key[26:]) || st.Blocks != 2 || !strings.Contains(out, "token [REDACTED") {
		t.Errorf("out = %q (%+v)", out, st)
	}
}

// A tool call cut off mid-value keeps its key context: what the stream left open is closed for
// the JSON layer, and the marker goes in without the closing quote the stream never sent.
func TestSSE_CutOffToolArguments(t *testing.T) {
	val := "a8f3k2m9" + "x7q1w4e6r5t0y2u8"
	var b strings.Builder
	for _, p := range []string{`{"api_key": "` + val[:12], val[12:]} {
		b.WriteString("data: " + mustMarshal(map[string]any{"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": p}}) + "\n\n")
	}
	out, _ := redactSSE(b.String())
	blocks, _ := anthropicTexts(t, out)
	if blocks[0] != `{"api_key": "[REDACTED:secret_value]` {
		t.Errorf("arguments = %q", blocks[0])
	}
}

// Only a real signature_delta's signature is kept; a line that merely mentions the words is read.
func TestSSE_SignatureIsKeptOnlyWhereItIs(t *testing.T) {
	key := fakes()["anthropic"]
	in := `data: {"type":"message_delta","x":{"signature_delta":1,"content_block_delta":1},"m":"` + key + `"}` + "\n\n"
	if out, _ := redactSSE(in); strings.Contains(out, key) {
		t.Errorf("leaked: %q", out)
	}
}

// Gemini streams: each candidate's text parts are one block. A line of no known shape is counted.
func TestSSE_GeminiAndUnknownShapes(t *testing.T) {
	key := fakes()["anthropic"]
	chunk := func(x string) string {
		return "data: " + mustMarshal(map[string]any{"candidates": []any{map[string]any{"index": 0,
			"content": map[string]any{"role": "model", "parts": []any{map[string]any{"text": x}}}}}}) + "\n\n"
	}
	if out, st := redactSSE(chunk("key "+key[:15]) + chunk(key[15:]+".")); strings.Contains(out, key[15:]) || st.Blocks != 1 {
		t.Errorf("gemini: %q (%+v)", out, st)
	}
	if _, st := redactSSE(`data: {"unknown":{"text":"x"}}` + "\n\n"); st.Other != 1 {
		t.Errorf("an unknown shape is not counted: %+v", st)
	}
}

// A delta line with deeply nested JSON beside its text (a function call's arguments, nested at a
// prompt's choosing) costs no more than reading it: only the delta fields' paths are recorded.
func TestSSE_DeepLinesAreCheap(t *testing.T) {
	line := func(depth, n int) []byte {
		args := strings.Repeat("[", depth) + strings.Repeat(`"a",`, n) + `"a"` + strings.Repeat("]", depth)
		return []byte(`data: {"candidates":[{"content":{"parts":[{"text":"x"},{"functionCall":{"name":"f","args":{"a":` + args + "}}}]}}]}\n\n")
	}
	for _, depth := range []int{1000, 5000} {
		in := line(depth, 60000)
		start := time.Now()
		out, _ := New().SSE(in)
		// timing: a generous bound on a cost that grew with the nesting depth before the fix
		if d := time.Since(start); d > 2*time.Second || !bytes.Equal(out, in) {
			t.Errorf("depth %d, %d bytes: %v (changed: %v)", depth, len(in), d, !bytes.Equal(out, in))
		}
	}
}

// A chat chunk without an id belongs to the completion before it; a stream with bare CR line
// endings is split into lines; a block index used again after message_stop is a new block.
func TestSSE_IdsLinesAndMessages(t *testing.T) {
	key := fakes()["github"]
	in := `data: {"id":"c1","choices":[{"index":0,"delta":{"content":"token ` + key[:15] + `"}}]}` + "\n\n" +
		`data: {"choices":[{"index":0,"delta":{"content":"` + key[15:] + ` end"}}]}` + "\n\n"
	if out, st := redactSSE(in); strings.Contains(out, key[15:]) || st.Blocks != 1 {
		t.Errorf("a chunk without an id: %q (%+v)", out, st)
	}
	cr := strings.ReplaceAll(anthropicStream([]string{"token " + key[:15], key[15:] + " end"}), "\n", "\r")
	if out, _ := redactSSE(cr); strings.Contains(out, key[15:]) || strings.Count(out, "\r") != strings.Count(cr, "\r") {
		t.Errorf("CR line endings: %q", out)
	}
	in = anthropicStream([]string{"end of " + key[:20]}) + anthropicStream([]string{key[20:] + " is not a key here"})
	if out, st := redactSSE(in); out != in || st.Blocks != 2 {
		t.Errorf("index 0 of two messages was joined (%+v): %q", st, out)
	}
}

// JSON sent as text (a model's JSON reply, in one chunk or many) keeps its keys as context, as a
// per-line JSON pass reads it; and a JSON document in one delta among text does too.
func TestSSE_JSONInTextDeltas(t *testing.T) {
	uuid := "0f1e2d3c-4b5a-" + "6978-8796-a5b4c3d2e1f0"
	doc := `{"api_key":["` + uuid + `"]}`
	textDelta := func(s string) string {
		return "data: " + mustMarshal(map[string]any{"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "text_delta", "text": s}}) + "\n\n"
	}
	for name, in := range map[string]string{
		"one chunk":       textDelta(doc),
		"split":           textDelta(doc[:20]) + textDelta(doc[20:]),
		"one among text":  textDelta("here it is: ") + textDelta(doc) + textDelta(" done"),
		"chat, one chunk": "data: " + mustMarshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": doc}}}}) + "\n\n",
	} {
		if out, _ := redactSSE(in); strings.Contains(out, uuid) {
			t.Errorf("%s: leaked: %q", name, out)
		}
	}
}

// Chat chunks: a completion id that changes between chunks does not split a block; content
// parts, a legacy function_call's arguments, and reasoning_details are reassembled too.
func TestSSE_ChatShapes(t *testing.T) {
	key := fakes()["github"]
	chunk := func(id string, delta map[string]any) string {
		m := map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta}}}
		if id != "" {
			m["id"] = id
		}
		return "data: " + mustMarshal(m) + "\n\n"
	}
	for name, in := range map[string]string{
		"id changes": chunk("c1", map[string]any{"content": "tok " + key[:15]}) + chunk("c2", map[string]any{"content": key[15:] + " end"}),
		"id later":   chunk("", map[string]any{"content": "tok " + key[:15]}) + chunk("c1", map[string]any{"content": key[15:] + " end"}),
		"content parts": chunk("c", map[string]any{"content": []any{map[string]any{"type": "text", "text": "tok " + key[:15]}}}) +
			chunk("c", map[string]any{"content": []any{map[string]any{"type": "text", "text": key[15:] + " end"}}}),
		"function_call": chunk("c", map[string]any{"function_call": map[string]any{"name": "f", "arguments": `{"cmd":"echo ` + key[:15]}}) +
			chunk("c", map[string]any{"function_call": map[string]any{"arguments": key[15:] + `"}`}}),
		"reasoning_details": chunk("c", map[string]any{"reasoning_details": []any{map[string]any{"type": "reasoning.text", "text": "tok " + key[:15]}}}) +
			chunk("c", map[string]any{"reasoning_details": []any{map[string]any{"type": "reasoning.text", "text": key[15:] + " end"}}}),
	} {
		if out, _ := redactSSE(in); strings.Contains(out, key[15:]) {
			t.Errorf("%s: leaked: %q", name, out)
		}
	}
}

// Two completions in one body are not joined: [DONE] ends one, and so does a choice's
// finish_reason. Joined, the glued words would defeat a secret's word boundary.
func TestSSE_CompletionsAreNotJoined(t *testing.T) {
	aws := fakes()["aws"]
	chunk := func(id, content string, finish any) string {
		return "data: " + mustMarshal(map[string]any{"id": id, "choices": []any{map[string]any{"index": 0,
			"delta": map[string]any{"content": content}, "finish_reason": finish}}}) + "\n\n"
	}
	for name, in := range map[string]string{
		"[DONE]":        chunk("a", "key: "+aws, nil) + "data: [DONE]\n\n" + chunk("b", "Back to you", nil) + "data: [DONE]\n\n",
		"finish_reason": chunk("a", "key: "+aws, nil) + chunk("a", "", "stop") + chunk("b", "Back to you", nil),
	} {
		out, st := redactSSE(in)
		if strings.Contains(out, aws) || st.Redacted[catAPIKey] != 1 || !strings.Contains(out, "Back to you") {
			t.Errorf("%s: %q (%+v)", name, out, st)
		}
	}
}

// A secret used as a JSON key in a text block that is JSON is found by the text pass, which runs
// beside the JSON layer; the stats count each secret once.
func TestSSE_SecretKeysAndCounts(t *testing.T) {
	gh := fakes()["github"]
	textDelta := func(s string) string {
		return "data: " + mustMarshal(map[string]any{"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "text_delta", "text": s}}) + "\n\n"
	}
	for name, in := range map[string]string{
		"one chunk": textDelta(`{"` + gh + `": "ci"}`),
		"split":     textDelta(`{"`+gh[:20]) + textDelta(gh[20:]+`": "ci"}`),
	} {
		if out, _ := redactSSE(in); strings.Contains(out, gh[20:]) {
			t.Errorf("%s: leaked: %q", name, out)
		}
	}
	_, st := redactSSE(textDelta("here: ") + textDelta(`{"note":"key `+gh+`"}`) + textDelta(" done"))
	if st.Redacted[catAPIKey] != 1 {
		t.Errorf("counted %v, want one api_key", st.Redacted)
	}
}

// A secret used as a key inside JSON in a string is found even when the same string holds a secret
// the JSON layer replaces: the text rules run over that replacement too.
func TestSSE_KeysInsideJSONInAString(t *testing.T) {
	gh, pw := fakes()["github"], fakePassword()+"x"
	args := `{"cfg":` + encodeJSONString(`{"`+gh+`":1,"password":"`+pw+`"}`) + `}`
	for _, cuts := range [][]int{nil, {10}, {10, 30, 50}} {
		var b strings.Builder
		for _, p := range splitAt(args, cuts) {
			b.WriteString("data: " + mustMarshal(map[string]any{"type": "content_block_delta", "index": 0,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": p}}) + "\n\n")
		}
		out, st := redactSSE(b.String())
		if strings.Contains(out, gh[8:]) || strings.Contains(out, pw) || st.Redacted[catAPIKey] != 1 || st.Redacted[catPassword] != 1 {
			t.Errorf("cuts %v: %q (%v)", cuts, out, st.Redacted)
		}
	}
}

// Two secrets in one literal, one found by the JSON layer and one only by the text rules reading
// the original bytes: both are redacted, and the literal stays valid.
func TestSSE_BothPassesFindingsSurvive(t *testing.T) {
	aws, pw := fakes()["aws"], "FMUZoDPVct"+"VxSsLZK98NiayL5CLWpy"
	doc := `{"note":"key ` + aws + `, password=` + pw + `</p>"}`
	for _, kind := range []string{"text_delta", "input_json_delta"} {
		field := map[string]string{"text_delta": "text", "input_json_delta": "partial_json"}[kind]
		for _, cuts := range [][]int{nil, {15, 40}} {
			var b strings.Builder
			for _, p := range splitAt(doc, cuts) {
				b.WriteString("data: " + mustMarshal(map[string]any{"type": "content_block_delta", "index": 0,
					"delta": map[string]any{"type": kind, field: p}}) + "\n\n")
			}
			out, _ := redactSSE(b.String())
			blocks, _ := anthropicTexts(t, out)
			if strings.Contains(out, aws) || strings.Contains(out, pw) || !json.Valid([]byte(blocks[0])) {
				t.Errorf("%s %v: %q", kind, cuts, blocks[0])
			}
		}
	}
}

// Counts are per block: an old marker in one block does not cancel a new one in another.
func TestSSE_CountsPerBlock(t *testing.T) {
	gh := fakes()["github"]
	textBlock := func(i int, s string) string {
		return "data: " + mustMarshal(map[string]any{"type": "content_block_delta", "index": i,
			"delta": map[string]any{"type": "text_delta", "text": s}}) + "\n\n"
	}
	in := textBlock(0, "key "+gh) + textBlock(1, "postgres://admin:x[REDACTED:api_key]extra@db.example.com/x")
	if _, st := redactSSE(in); st.Redacted[catAPIKey] != 1 || st.Redacted[catPassword] != 1 {
		t.Errorf("counted %v", st.Redacted)
	}
}

// A tool call cut off inside a \u escape keeps its key context.
func TestSSE_CutOffInsideAUnicodeEscape(t *testing.T) {
	val := "abcdEFGH1234" + "ijklMNOP5678"
	bs := string([]byte{92}) // a backslash, built so no tool decodes the escape
	for _, tail := range []string{bs + "u00", bs + "u", bs + "uD83D" + bs + "uDE"} {
		in := "data: " + mustMarshal(map[string]any{"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": `{"api_key":"` + val + tail}}) + "\n\n"
		if out, _ := redactSSE(in); strings.Contains(out, val) {
			t.Errorf("cut at %q: leaked: %q", tail, out)
		}
	}
}

// Many secrets inside one streamed JSON literal (a Write tool call of a log file): merging the
// text rules' findings into it is linear too.
func TestSSE_ManySecretsInOneLiteral(t *testing.T) {
	stream := func(lines int) []byte {
		var log strings.Builder
		for range lines {
			log.WriteString("line " + fakes()["github"] + " ok\n")
		}
		args := `{"file_path":"/tmp/app.log","content":` + encodeJSONString(log.String()) + `}`
		var b strings.Builder
		for i := 0; i < len(args); i += 200 {
			b.WriteString("data: " + mustMarshal(map[string]any{"type": "content_block_delta", "index": 0,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": args[i:min(len(args), i+200)]}}) + "\n\n")
		}
		return []byte(b.String())
	}
	small, large := stream(1250), stream(10000)
	sseGrowth(t, small, large)
}

// A marker already in the text is not counted again.
func TestSSE_CountsOnlyNewMarkers(t *testing.T) {
	gh := fakes()["github"]
	in := "data: " + mustMarshal(map[string]any{"type": "content_block_delta", "index": 0,
		"delta": map[string]any{"type": "input_json_delta", "partial_json": `{"note":"was [REDACTED:api_key] now ` + gh + `"}`}}) + "\n\n"
	if _, st := redactSSE(in); st.Redacted[catAPIKey] != 1 {
		t.Errorf("counted %v, want one api_key", st.Redacted)
	}
}

// A tool call cut off after a key, or inside true/false/null, keeps its key context; and closing
// a deeply nested cut-off call is linear.
func TestSSE_CutOffAfterAKey(t *testing.T) {
	pw := "correct horse " + "battery staple"
	for _, tail := range []string{`,"not`, `,"note"`, `,"note":tr`, `,"n":nul`, `,`} {
		in := "data: " + mustMarshal(map[string]any{"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": `{"password":"` + pw + `"` + tail}}) + "\n\n"
		if out, _ := redactSSE(in); strings.Contains(out, pw) {
			t.Errorf("cut at %q: leaked: %q", tail, out)
		}
	}
	nested := func(n int) []byte {
		var b strings.Builder
		for b.Len() < n {
			b.WriteString("data: " + mustMarshal(map[string]any{"type": "content_block_delta", "index": 0,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": strings.Repeat(`{"a":[`, 200)}}) + "\n\n")
		}
		return []byte(b.String())
	}
	small, large := nested(256<<10), nested(2<<20)
	sseGrowth(t, small, large)
}

// sseGrowth fails t when redacting large, a stream about 8 times small, takes more than
// maxGrowth times as long for 8 times the input (#2176; growth normalizes the ratio to the
// streams' real sizes). The streams it is given were halved once for CI time: the ratio is
// unchanged, but a rescan whose added cost is small next to the linear base needs twice the
// weight to reach the bound, so it is caught a few commits later than before.
func sseGrowth(t *testing.T, small, large []byte) {
	t.Helper()
	ds, dl, ratio := growth(func() { New().SSE(small) }, func() { New().SSE(large) }, len(small), len(large), 8)
	t.Logf("%v at %d bytes, %v at %d (x%.1f for 8 times the input; raw x%.1f)", ds, len(small), dl, len(large), ratio, raw(ratio, len(small), len(large), 8))
	if ratio > maxGrowth {
		t.Errorf("x%.1f for 8 times the input (really %.1f times): not linear", ratio, float64(len(large))/float64(len(small)))
	}
}

// An audio transcript is reassembled, and reasoning_details by each item's own index.
func TestSSE_TranscriptAndReasoningDetails(t *testing.T) {
	gh := fakes()["github"]
	chunk := func(delta map[string]any) string {
		return "data: " + mustMarshal(map[string]any{"id": "c", "choices": []any{map[string]any{"index": 0, "delta": delta}}}) + "\n\n"
	}
	in := chunk(map[string]any{"audio": map[string]any{"transcript": "tok " + gh[:15]}}) +
		chunk(map[string]any{"audio": map[string]any{"transcript": gh[15:] + " end"}})
	if out, _ := redactSSE(in); strings.Contains(out, gh[15:]) {
		t.Errorf("transcript: %q", out)
	}
	in = chunk(map[string]any{"reasoning_details": []any{map[string]any{"type": "reasoning.encrypted", "data": "zz"},
		map[string]any{"type": "reasoning.text", "index": 0, "text": "tok " + gh[:15]}}}) +
		chunk(map[string]any{"reasoning_details": []any{map[string]any{"type": "reasoning.text", "index": 0, "text": gh[15:] + " end"}}})
	if out, _ := redactSSE(in); strings.Contains(out, gh[15:]) {
		t.Errorf("reasoning_details: %q", out)
	}
}

// A tool call cut off inside an escape: the marker goes in without a closing quote.
func TestSSE_CutOffInsideAnEscape(t *testing.T) {
	key := fakes()["github"]
	var b strings.Builder
	for _, p := range []string{`{"cmd":"echo ` + key[:12], key[12:] + ` \`} {
		b.WriteString("data: " + mustMarshal(map[string]any{"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": p}}) + "\n\n")
	}
	out, _ := redactSSE(b.String())
	blocks, _ := anthropicTexts(t, out)
	if blocks[0] != `{"cmd":"echo [REDACTED:api_key] ` && blocks[0] != `{"cmd":"echo [REDACTED:api_key]` {
		t.Errorf("arguments = %q", blocks[0])
	}
}

// Dense deltas with many secrets: mapping the edits back is linear too.
func TestSSE_LinearWithManySecrets(t *testing.T) {
	stream := func(n int) []byte {
		text := strings.Repeat("ab "+fakes()["github"]+" cd ", n/(len(fakes()["github"])+6)/5)
		var deltas []string
		for i := 0; i < len(text); i += 30 {
			deltas = append(deltas, text[i:min(len(text), i+30)])
		}
		return []byte(anthropicStream(deltas))
	}
	small, large := stream(256<<10), stream(2<<20)
	sseGrowth(t, small, large)
}

// Property: random streams of text blocks with planted secrets, cut into random deltas. Each
// block reassembles to Find applied to its input text, no planted secret survives, and the stream
// keeps its events and valid JSON.
func TestSSE_RandomStreams(t *testing.T) {
	rng := rand.New(rand.NewPCG(9, 10))
	secrets := []string{fakes()["anthropic"], fakes()["github"], fakes()["aws"], fakeJWT(), "password=" + fakePassword() + "x"}
	words := []string{"hello ", "a \"quote\" ", "<b>tag</b> ", "é ", "line\nbreak ", "tab\t", "back\\slash ", "x "}
	redacted := 0
	for range 500 {
		var texts []string
		var blocks [][]string
		for range 1 + rng.IntN(3) {
			var b strings.Builder
			for range 3 + rng.IntN(8) {
				b.WriteString(words[rng.IntN(len(words))])
				if rng.IntN(4) == 0 {
					b.WriteString(secrets[rng.IntN(len(secrets))] + " ")
				}
			}
			text := b.String()
			cuts := make([]int, rng.IntN(15))
			for i := range cuts {
				cuts[i] = 1 + rng.IntN(len(text)-1)
			}
			texts = append(texts, text)
			blocks = append(blocks, splitAt(text, cuts))
		}
		in := anthropicStream(blocks...)
		out, st := redactSSE(in)
		for _, n := range st.Redacted {
			redacted += n
		}
		if len(dataLines(out)) != len(dataLines(in)) {
			t.Fatalf("event count changed:\n%s", in)
		}
		got, _ := anthropicTexts(t, out)
		for i, text := range texts {
			if want := Apply(text, New().Find(text, Context{})); got[i] != want {
				t.Fatalf("block %d = %q, want %q", i, got[i], want)
			}
		}
		for _, s := range secrets {
			if strings.Contains(out, s) {
				t.Fatalf("leaked %q", s)
			}
		}
	}
	if redacted < 100 {
		t.Errorf("only %d redactions: too few planted secrets to test anything", redacted)
	}
}

// Many tiny deltas: linear in the stream's size.
func TestSSE_Linear(t *testing.T) {
	stream := func(n int) []byte {
		var deltas []string
		for len(deltas)*140 < n { // about 140 bytes an event
			deltas = append(deltas, "word sk-ant ")
		}
		return []byte(anthropicStream(deltas))
	}
	small, large := stream(128<<10), stream(1<<20)
	sseGrowth(t, small, large)
}

// FuzzSSE: any input; when every data line of the input is valid JSON, every data line of the
// output is too, and the number of lines stays.
func FuzzSSE(f *testing.F) {
	f.Add(anthropicStream([]string{"my key ", fakes()["anthropic"][:10], fakes()["anthropic"][10:]}))
	f.Add("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"" + fakes()["github"] + "\"}}]}\n\n")
	f.Add("data: [DONE]\n\n")
	f.Fuzz(func(t *testing.T, in string) {
		out, _ := redactSSE(in)
		allJSON := true
		for _, d := range dataLines(in) {
			allJSON = allJSON && json.Valid([]byte(d))
		}
		if allJSON {
			for _, d := range dataLines(out) {
				if !json.Valid([]byte(d)) {
					t.Fatalf("invalid data line %q from %q", d, in)
				}
			}
		}
		if strings.Count(out, "\n") != strings.Count(in, "\n") && strings.Contains(in, "data:") {
			t.Fatalf("line count changed: %q -> %q", in, out)
		}
	})
}
