package content

import (
	"encoding/json"
	"strings"
	"testing"
)

// orderedAnthropic is a Messages API stream with one block of the given deltas, its lines in the
// API's own field order ("type" first), so a line cut mid-text still says what it is. kind is
// "text" (text_delta.text) or "json" (input_json_delta.partial_json). It returns the stream and
// where the last delta's data line starts and ends.
func orderedAnthropic(kind string, deltas []string) (stream string, lastStart, lastEnd int) {
	var b strings.Builder
	b.WriteString("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"role\":\"assistant\",\"content\":[]}}\n\n")
	b.WriteString("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
	for _, d := range deltas {
		b.WriteString("event: content_block_delta\n")
		lastStart = b.Len()
		if kind == "json" {
			b.WriteString(`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":` + encodeJSONString(d) + `}}`)
		} else {
			b.WriteString(`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":` + encodeJSONString(d) + `}}`)
		}
		lastEnd = b.Len()
		b.WriteString("\n\n")
	}
	b.WriteString("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
	return b.String(), lastStart, lastEnd
}

// cutBlock is block 0's text in a stream whose last line may be cut mid-JSON: that line is read
// closed (closeJSON). ok is false when a whole line is not JSON.
func cutBlock(s string) (text string, ok bool) {
	lines := dataLines(s)
	for i, l := range lines {
		if i == len(lines)-1 && !strings.HasSuffix(s, "\n") && !json.Valid([]byte(l)) {
			l, _ = closeJSON(l)
		}
		var ev struct {
			Type  string `json:"type"`
			Delta struct {
				Text        string `json:"text"`
				PartialJSON string `json:"partial_json"`
			} `json:"delta"`
		}
		if json.Unmarshal([]byte(l), &ev) != nil {
			return "", false
		}
		if ev.Type == "content_block_delta" {
			text += ev.Delta.Text + ev.Delta.PartialJSON
		}
	}
	return text, true
}

// From the bot review: a capture cut mid-line (the body capped at its size, or a stream that
// broke). The cut delta joins its block, so the block that comes out is the text that was there,
// redacted whole, whatever byte the cut falls on.
func TestSSE_CutMidLineJoinsItsBlock(t *testing.T) {
	key := fakes()["anthropic"]
	for name, deltas := range map[string][]string{
		"password": {"run: export DB_PASSWORD=Hnt7", "rQx2Lp9vKw3Zq now"},
		"key":      {"my key is " + key[:12], key[12:] + " - keep it safe"},
	} {
		full, ls, le := orderedAnthropic("text", deltas)
		for c := ls + 1; c < le; c++ {
			in := full[:c]
			visible, ok := cutBlock(in)
			if !ok {
				t.Fatalf("%s: the test's own stream does not read at %d", name, c)
			}
			// Redacted whole, and its end read as a clipped text's: "DB_PASSWORD=Hnt7" at the cut
			// is the start of a password.
			want, _ := RedactCutKey(Apply(visible, New().Find(visible, Context{})))
			out, _ := redactSSE(in)
			got, ok := cutBlock(out)
			if !ok || got != want {
				t.Fatalf("%s cut at %d: block = %q (readable %v), want %q\n%s", name, c, got, ok, want, out)
			}
		}
	}
	// The bot's case: before the fix the whole password came through.
	full, _, _ := orderedAnthropic("text", []string{"run: export DB_PASSWORD=Hnt7", "rQx2Lp9vKw3Zq now"})
	in := full[:strings.Index(full, " now")]
	if out, st := redactSSE(in); strings.Contains(out, "Hnt7") || strings.Contains(out, "rQx2") {
		t.Errorf("a cut capture: %q (%+v)", out, st)
	}
}

// From the bot's second review: a chat chunk with logprobs, in the API's field order, cut at every
// byte of its last line. A cut inside a number ("logprob":- or -0.) must still close the line, so
// the delta and its logprob token join their blocks and the password is replaced whole.
func TestSSE_CutMidLineChatLogprobs(t *testing.T) {
	chunk := func(tok string) string {
		return `data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"gpt","choices":[{"index":0,"delta":{"content":` +
			encodeJSONString(tok) + `},"logprobs":{"content":[{"token":` + encodeJSONString(tok) +
			`,"logprob":-0.0012,"bytes":[],"top_logprobs":[]}],"refusal":null},"finish_reason":null}]}`
	}
	first := chunk("run: export DB_PASSWORD=Hnt7") + "\n\n"
	last := chunk("rQx2Lp9vKw3Zq now")
	full := first + last
	for c := len(first) + len("data: {"); c < len(full); c++ {
		out, st := redactSSE(full[:c])
		if strings.Contains(out, "Hnt7") || strings.Contains(out, "rQx2") {
			t.Fatalf("cut at %d (%q): %q (%+v)", c-len(first), full[c-12:c], out, st)
		}
		if st.Unassembled != 0 {
			t.Fatalf("cut at %d (%q): the line was not read as an event (%+v)", c-len(first), full[c-12:c], st)
		}
	}
	// The bot's two cuts, in the logprob's number.
	for _, at := range []string{`"logprob":-`, `"logprob":-0.`} {
		i := strings.LastIndex(full, at) + len(at)
		if out, st := redactSSE(full[:i]); strings.Contains(out, "rQx2") || !st.CutOff {
			t.Errorf("cut after %s: %q (%+v)", at, out, st)
		}
	}
}

// The same for a tool call's arguments: the visible part of a key's tail, past the cut, is never
// kept.
func TestSSE_CutMidLineToolArguments(t *testing.T) {
	key := fakes()["anthropic"]
	head, tail := `{"command": "export TOKEN=`+key[:20], key[20:]+`"}`
	full, ls, le := orderedAnthropic("json", []string{head, tail})
	start := strings.Index(full[ls:le], `"partial_json":"`) + ls + len(`"partial_json":"`)
	for c := start + 8; c < le; c++ {
		visibleTail := full[start:min(c, start+len(key)-20)]
		out, _ := redactSSE(full[:c])
		if strings.Contains(out, key[8:20]) || len(visibleTail) >= 8 && strings.Contains(out, visibleTail[:8]) {
			t.Fatalf("cut at %d: %q", c, out)
		}
	}
}

// From the bot review: logprobs spell the streamed text again, a few characters per token. A key
// split over tokens is found in them too; a changed token's bytes are its new text's, and its
// alternatives, which spell the old text, are emptied. Chat completions and the Responses API.
func TestSSE_LogprobTokens(t *testing.T) {
	key := fakes()["openai"]
	text := "the key is " + key + " ok"
	var toks []string
	for i := 0; i < len(text); i += 4 {
		toks = append(toks, text[i:min(i+4, len(text))])
	}
	entry := func(tok string) map[string]any {
		bs := make([]int, len(tok))
		for i := range tok {
			bs[i] = int(tok[i])
		}
		return map[string]any{"token": tok, "logprob": -0.1, "bytes": bs,
			"top_logprobs": []any{map[string]any{"token": tok, "logprob": -0.1, "bytes": bs}}}
	}
	var chat, responses strings.Builder
	for _, tok := range toks {
		chat.WriteString("data: " + mustMarshal(map[string]any{"id": "c1", "object": "chat.completion.chunk",
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": tok},
				"logprobs": map[string]any{"content": []any{entry(tok)}}}}}) + "\n\n")
		responses.WriteString("event: response.output_text.delta\ndata: " + mustMarshal(map[string]any{
			"type": "response.output_text.delta", "item_id": "msg_1", "output_index": 0, "content_index": 0,
			"delta": tok, "logprobs": []any{entry(tok)}}) + "\n\n")
	}
	chat.WriteString("data: [DONE]\n\n")
	for name, in := range map[string]string{"chat": chat.String(), "responses": responses.String()} {
		out, _ := redactSSE(in)
		var tokens, bytesText strings.Builder
		for _, l := range dataLines(out) {
			if l == "[DONE]" {
				continue
			}
			mustBeJSON(t, name, l)
			var ev struct {
				Logprobs []logprobEntry `json:"logprobs"`
				Choices  []struct {
					Logprobs struct {
						Content []logprobEntry `json:"content"`
					} `json:"logprobs"`
				} `json:"choices"`
			}
			if err := json.Unmarshal([]byte(l), &ev); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			es := ev.Logprobs
			if len(ev.Choices) > 0 {
				es = ev.Choices[0].Logprobs.Content
			}
			for _, e := range es {
				tokens.WriteString(e.Token)
				var b []byte
				for _, v := range e.Bytes {
					b = append(b, byte(v))
				}
				bytesText.Write(b)
				if string(b) != e.Token {
					t.Errorf("%s: bytes %v are not the token %q", name, e.Bytes, e.Token)
				}
				if e.Token != "" && !strings.Contains(text, e.Token) && len(e.Top) != 0 {
					t.Errorf("%s: a changed token %q keeps its alternatives", name, e.Token)
				}
			}
		}
		for _, s := range []string{tokens.String(), bytesText.String(), out} {
			if strings.Contains(s, key[8:]) {
				t.Errorf("%s: the key is spelled out in the logprobs: %q", name, s)
			}
		}
		if !strings.Contains(tokens.String(), "[REDACTED:") {
			t.Errorf("%s: no marker in the logprob tokens: %q", name, tokens.String())
		}
	}
}

// From the hostile review: the Responses API repeats the logprobs whole on events that are not
// deltas: output_text.done at its top, content_part.done in its part, output_item.done in its
// item, and response.completed in its output, 8 levels deep. Each is a block of its own.
func TestSSE_LogprobTokensOnDoneEvents(t *testing.T) {
	key := fakes()["openai"]
	text := "the key is " + key + " ok"
	var lp []any
	for i := 0; i < len(text); i += 4 {
		tok := text[i:min(i+4, len(text))]
		bs := make([]int, len(tok))
		for j := range tok {
			bs[j] = int(tok[j])
		}
		lp = append(lp, map[string]any{"token": tok, "logprob": -0.1, "bytes": bs,
			"top_logprobs": []any{map[string]any{"token": tok, "logprob": -0.1, "bytes": bs}}})
	}
	part := map[string]any{"type": "output_text", "text": text, "logprobs": lp}
	item := map[string]any{"type": "message", "id": "msg_1", "content": []any{part}}
	ids := map[string]any{"item_id": "msg_1", "output_index": 0, "content_index": 0}
	event := func(typ string, fields map[string]any) string {
		m := map[string]any{"type": typ}
		for k, v := range fields {
			m[k] = v
		}
		return "event: " + typ + "\ndata: " + mustMarshal(m) + "\n\n"
	}
	with := func(a, b map[string]any) map[string]any {
		m := map[string]any{}
		for k, v := range a {
			m[k] = v
		}
		for k, v := range b {
			m[k] = v
		}
		return m
	}
	for name, in := range map[string]string{
		"output_text.done":  event("response.output_text.done", with(ids, map[string]any{"text": text, "logprobs": lp})),
		"content_part.done": event("response.content_part.done", with(ids, map[string]any{"part": part})),
		"output_item.done":  event("response.output_item.done", map[string]any{"output_index": 0, "item": item}),
		"completed":         event("response.completed", map[string]any{"response": map[string]any{"id": "r1", "output": []any{item}}}),
	} {
		out, _ := redactSSE(in)
		for _, l := range dataLines(out) {
			mustBeJSON(t, name, l)
			var toks strings.Builder
			collectStrings(l, "token", &toks)
			if strings.Contains(toks.String(), key[8:]) {
				t.Errorf("%s: the logprob tokens spell the key: %q", name, toks.String())
			}
			if !strings.Contains(toks.String(), "[REDACTED:") {
				t.Errorf("%s: no marker in the logprob tokens: %q", name, toks.String())
			}
			// The bytes, the alternatives' included, spell no part of the key's tail either.
			var bs strings.Builder
			collectBytes(l, &bs)
			if strings.Contains(bs.String(), key[8:16]) {
				t.Errorf("%s: the logprob bytes spell the key: %q", name, bs.String())
			}
		}
	}
}

// From the hostile review: a legacy completion (/v1/completions, as vLLM and gateways stream it)
// has its logprobs as choices[k].logprobs.tokens, strings, and top_logprobs, one object per token.
func TestSSE_LegacyCompletionLogprobs(t *testing.T) {
	key := fakes()["openai"]
	text := "the key is " + key + " ok"
	var toks []string
	var top []any
	for i := 0; i < len(text); i += 4 {
		toks = append(toks, text[i:min(i+4, len(text))])
		top = append(top, map[string]any{text[i:min(i+4, len(text))]: -0.1})
	}
	in := "data: " + mustMarshal(map[string]any{"object": "text_completion", "choices": []any{map[string]any{
		"index": 0, "text": text, "logprobs": map[string]any{"tokens": toks, "top_logprobs": top,
			"token_logprobs": make([]float64, len(toks))}}}}) + "\n\ndata: [DONE]\n\n"
	out, _ := redactSSE(in)
	if strings.Contains(out, key[8:16]) {
		t.Errorf("key kept: %q", out)
	}
	for _, l := range dataLines(out) {
		if l == "[DONE]" {
			continue
		}
		mustBeJSON(t, "legacy", l)
		var ev struct {
			Choices []struct {
				Logprobs struct {
					Tokens []string         `json:"tokens"`
					Top    []map[string]any `json:"top_logprobs"`
				} `json:"logprobs"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(l), &ev); err != nil {
			t.Fatal(err)
		}
		got := strings.Join(ev.Choices[0].Logprobs.Tokens, "")
		if strings.Contains(got, key[8:]) || !strings.Contains(got, "[REDACTED:") {
			t.Errorf("tokens: %q", got)
		}
		if len(ev.Choices[0].Logprobs.Top) != 0 {
			t.Errorf("alternatives kept: %v", ev.Choices[0].Logprobs.Top)
		}
	}
}

// From the hostile review: a capture cut inside a key leaves a fragment shorter than the key's
// rule. The block the cut left open has its end read as RedactCutKey reads a clipped text.
func TestSSE_CutInsideAKey(t *testing.T) {
	key := fakes()["github"]
	for _, n := range []int{6, 12, 30} {
		in := `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"my token ` + key[:n]
		out, st := redactSSE(in)
		if strings.Contains(out, key[4:n]) || !st.CutOff {
			t.Errorf("cut at %d: %q (CutOff %v)", n, out, st.CutOff)
		}
	}
	// The cut may fall in a later line: the block before it still stops mid-key.
	in := `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"my token ` + key[:12] + `"}}` + "\n\nda"
	if out, _ := redactSSE(in); strings.Contains(out, key[4:12]) {
		t.Errorf("cut after the line: %q", out)
	}
	// A whole body ending in a key prefix is not a cut key.
	in = `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"prefix ghp_"}}` + "\n\n"
	if out, _ := redactSSE(in); out != in {
		t.Errorf("changed: %q", out)
	}
}

// collectBytes appends the text of every "bytes" array of numbers in line's JSON.
func collectBytes(line string, b *strings.Builder) {
	var v any
	if json.Unmarshal([]byte(line), &v) != nil {
		return
	}
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, c := range x {
				if a, ok := c.([]any); ok && k == "bytes" {
					for _, n := range a {
						if f, ok := n.(float64); ok {
							b.WriteByte(byte(f))
						}
					}
					continue
				}
				walk(c)
			}
		case []any:
			for _, c := range x {
				walk(c)
			}
		}
	}
	walk(v)
}

// collectStrings appends every string under key in line's JSON.
func collectStrings(line, key string, b *strings.Builder) {
	var v any
	if json.Unmarshal([]byte(line), &v) != nil {
		return
	}
	var walk func(v any, k string)
	walk = func(v any, k string) {
		switch x := v.(type) {
		case map[string]any:
			for kk, c := range x {
				walk(c, kk)
			}
		case []any:
			for _, c := range x {
				walk(c, k)
			}
		case string:
			if k == key {
				b.WriteString(x)
			}
		}
	}
	walk(v, "")
}

// logprobEntry is one logprobs entry as the providers send it.
type logprobEntry struct {
	Token string            `json:"token"`
	Bytes []int             `json:"bytes"`
	Top   []json.RawMessage `json:"top_logprobs"`
}

// From the bot review: a mapping that appends a token after the original is used up is not an
// edit: tokenEdits says so, and MapSSEBlocks keeps the block, instead of panicking.
func TestTokenEdits_AnAppendingMapping(t *testing.T) {
	for _, mapped := range []string{"abc[REDACTED:a]z[REDACTED:b]", "abc[REDACTED:a] [REDACTED:b]"} {
		if reps, ok := tokenEdits("abc", mapped, testTokens); ok {
			t.Errorf("%q: ok with %v, want not ok", mapped, reps)
		}
	}
	in := `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"abc"}}` + "\n\n"
	out := MapSSEBlocks([]byte(in), func(text string, _ bool) (string, func()) {
		return text + "[REDACTED:a] [REDACTED:b]", nil
	}, testTokens)
	if string(out) != in {
		t.Errorf("changed: %s", out)
	}
}
