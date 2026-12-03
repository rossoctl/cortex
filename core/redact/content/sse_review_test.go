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
			want := Apply(visible, New().Find(visible, Context{}))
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
