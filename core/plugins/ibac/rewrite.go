package ibac

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/rossoctl/cortex/core/parse/inference"
)

// refuseNote is the text that replaces a refused tool call. The judge's reason is usually
// a sentence with its own period, so it is removed before the note adds one.
func refuseNote(name, reason string) string {
	reason = strings.TrimRight(strings.TrimSpace(reason), ".")
	return "[The agent gateway refused this " + name + " call: " + reason + ". The command did not run.]"
}

// refuseToolCalls rebuilds an answer with each tool call whose position is a key of
// notes replaced by its note. A position is the 0-based index of the call in wire order,
// the order in which inference.FinishResponse lists ToolCalls. protocol is
// inference.ProtocolAnthropicMessages or inference.ProtocolChatCompletions; sse selects
// the streamed form. An empty notes map returns body unchanged. An error means the body
// is not in the expected shape, or a position is not in it.
func refuseToolCalls(protocol string, sse bool, body []byte, notes map[int]string) ([]byte, error) {
	if len(notes) == 0 {
		return body, nil
	}
	var (
		out     []byte
		matched int
		err     error
	)
	switch {
	case protocol == inference.ProtocolAnthropicMessages && sse:
		out, matched = refuseAnthropicSSE(body, notes)
	case protocol == inference.ProtocolAnthropicMessages:
		out, matched, err = refuseAnthropicJSON(body, notes)
	case protocol == inference.ProtocolChatCompletions && sse:
		out, matched = refuseChatSSE(body, notes)
	case protocol == inference.ProtocolChatCompletions:
		out, matched, err = refuseChatJSON(body, notes)
	default:
		return nil, fmt.Errorf("cannot rewrite a %q answer", protocol)
	}
	if err != nil {
		return nil, err
	}
	if matched != len(notes) {
		return nil, fmt.Errorf("found %d of the %d refused tool calls in the answer", matched, len(notes))
	}
	return out, nil
}

// joinNotes joins the notes in position order.
func joinNotes(notes map[int]string) string {
	var b strings.Builder
	for i, p := range slices.Sorted(maps.Keys(notes)) {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(notes[p])
	}
	return b.String()
}

type textBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func refuseAnthropicJSON(body []byte, notes map[int]string) ([]byte, int, error) {
	content := gjson.GetBytes(body, "content")
	if !gjson.ValidBytes(body) || !content.IsArray() {
		return nil, 0, fmt.Errorf("the answer has no content array")
	}
	out, pos, matched, left := body, 0, 0, 0
	var err error
	for i, b := range content.Array() {
		if b.Get("type").String() != "tool_use" {
			continue
		}
		if note, ok := notes[pos]; ok {
			if out, err = sjson.SetBytes(out, fmt.Sprintf("content.%d", i), textBlock{"text", note}); err != nil {
				return nil, 0, err
			}
			matched++
		} else {
			left++
		}
		pos++
	}
	if left == 0 && matched > 0 {
		out, err = sjson.SetBytes(out, "stop_reason", "end_turn")
	}
	return out, matched, err
}

// shortcut: only choice 0 is rewritten; upgrade if an agent sends n > 1.
const chatMessage = "choices.0.message"

func refuseChatJSON(body []byte, notes map[int]string) ([]byte, int, error) {
	tcs := gjson.GetBytes(body, chatMessage+".tool_calls")
	if !gjson.ValidBytes(body) || !tcs.IsArray() {
		return nil, 0, fmt.Errorf("the answer has no tool_calls array")
	}
	n := len(tcs.Array())
	matched := 0
	for p := range notes {
		if p >= 0 && p < n {
			matched++
		}
	}
	out := body
	var err error
	if matched == n {
		if out, err = sjson.DeleteBytes(out, chatMessage+".tool_calls"); err == nil {
			out, err = sjson.SetBytes(out, "choices.0.finish_reason", "stop")
		}
	} else {
		for i := n - 1; i >= 0 && err == nil; i-- {
			if _, ok := notes[i]; ok {
				out, err = sjson.DeleteBytes(out, fmt.Sprintf("%s.tool_calls.%d", chatMessage, i))
			}
		}
	}
	if err != nil {
		return nil, 0, err
	}
	text := joinNotes(notes)
	if c := gjson.GetBytes(body, chatMessage+".content"); c.Type == gjson.String && c.String() != "" {
		text = c.String() + "\n\n" + text
	}
	out, err = sjson.SetBytes(out, chatMessage+".content", text)
	return out, matched, err
}

// sseEvents splits an SSE body into events, each with its blank line. It accepts \n and
// \r\n line ends, and keeps every byte.
func sseEvents(body []byte) [][]byte {
	var out [][]byte
	for len(body) > 0 {
		i, n := bytes.Index(body, []byte("\n\n")), 2
		if j := bytes.Index(body, []byte("\r\n\r\n")); j >= 0 && (i < 0 || j < i) {
			i, n = j, 4
		}
		if i < 0 {
			return append(out, body)
		}
		out = append(out, body[:i+n])
		body = body[i+n:]
	}
	return out
}

// dataSpan gives the span of the payload of an event's first data line.
func dataSpan(ev []byte) (start, end int, ok bool) {
	for off := 0; off < len(ev); {
		eol := bytes.IndexByte(ev[off:], '\n')
		if eol < 0 {
			eol = len(ev)
		} else {
			eol += off
		}
		if rest, found := bytes.CutPrefix(ev[off:eol], []byte("data:")); found {
			start = off + 5
			if len(rest) > 0 && rest[0] == ' ' {
				start++
			}
			end = eol
			if end > start && ev[end-1] == '\r' {
				end--
			}
			return start, end, true
		}
		off = eol + 1
	}
	return 0, 0, false
}

// withData gives ev with its data payload (span s:e) replaced.
func withData(ev []byte, s, e int, data []byte) []byte {
	return slices.Concat(ev[:s], data, ev[e:])
}

// newEvent builds an event with the line end of ref. name "" gives no event line.
func newEvent(ref []byte, name string, data []byte) []byte {
	eol := "\n"
	if bytes.Contains(ref, []byte("\r\n")) {
		eol = "\r\n"
	}
	var b bytes.Buffer
	if name != "" {
		b.WriteString("event: " + name + eol)
	}
	b.WriteString("data: ")
	b.Write(data)
	b.WriteString(eol + eol)
	return b.Bytes()
}

func refuseAnthropicSSE(body []byte, notes map[int]string) ([]byte, int) {
	var out bytes.Buffer
	refused := map[int64]bool{} // content block index of a refused tool_use
	pos, matched := 0, 0
	for _, ev := range sseEvents(body) {
		s, e, ok := dataSpan(ev)
		if !ok {
			out.Write(ev)
			continue
		}
		d := ev[s:e]
		switch gjson.GetBytes(d, "type").String() {
		case "content_block_start":
			if gjson.GetBytes(d, "content_block.type").String() != "tool_use" {
				break
			}
			note, isRefused := notes[pos]
			pos++
			if !isRefused {
				break
			}
			matched++
			n := gjson.GetBytes(d, "index").Int()
			refused[n] = true
			start := fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"text","text":""}}`, n)
			delta, _ := sjson.SetBytes(fmt.Appendf(nil, `{"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":""}}`, n), "delta.text", note)
			out.Write(withData(ev, s, e, []byte(start)))
			out.Write(newEvent(ev, "content_block_delta", delta))
			continue
		case "content_block_delta":
			if refused[gjson.GetBytes(d, "index").Int()] {
				continue
			}
		case "message_delta":
			if matched > 0 && matched == pos {
				if nd, err := sjson.SetBytes(d, "delta.stop_reason", "end_turn"); err == nil {
					out.Write(withData(ev, s, e, nd))
					continue
				}
			}
		}
		out.Write(ev)
	}
	return out.Bytes(), matched
}

// chatNoteChunk builds the chunk that carries the notes, with the ids of ref.
func chatNoteChunk(ref []byte, text string) []byte {
	out := []byte("{}")
	for _, k := range []string{"id", "object", "created", "model"} {
		if v := gjson.GetBytes(ref, k); v.Exists() {
			out, _ = sjson.SetRawBytes(out, k, []byte(v.Raw))
		}
	}
	out, _ = sjson.SetRawBytes(out, "choices", []byte(`[{"index":0,"delta":{"content":""},"finish_reason":null}]`))
	out, _ = sjson.SetBytes(out, "choices.0.delta.content", text)
	return out
}

func refuseChatSSE(body []byte, notes map[int]string) ([]byte, int) {
	var out bytes.Buffer
	posOf := map[int64]int{} // delta.tool_calls[].index -> position, in first-seen order
	newIdx := map[int]int{}  // position of a kept call -> its index once refused calls are gone
	matched := 0
	var ref, refEv []byte // the last chunk, for the note chunk's ids
	sawText, noteDone := false, false
	writeNote := func() {
		if noteDone || ref == nil {
			return
		}
		text := joinNotes(notes)
		if sawText {
			text = "\n\n" + text
		}
		out.Write(newEvent(refEv, "", chatNoteChunk(ref, text)))
		noteDone = true
	}
	for _, ev := range sseEvents(body) {
		s, e, ok := dataSpan(ev)
		if !ok {
			out.Write(ev)
			continue
		}
		d := ev[s:e]
		if string(d) == "[DONE]" {
			writeNote()
			out.Write(ev)
			continue
		}
		c := gjson.GetBytes(d, "choices.0")
		if !gjson.ValidBytes(d) || !c.Exists() || c.Get("index").Int() != 0 {
			out.Write(ev)
			continue
		}
		ref, refEv = d, ev
		if t := c.Get("delta.content"); t.Type == gjson.String && t.String() != "" {
			sawText = true
		}
		nd := d
		if tcs := c.Get("delta.tool_calls"); tcs.IsArray() {
			arr := tcs.Array()
			var drop []int
			for i, tc := range arr {
				wi := tc.Get("index").Int()
				p, seen := posOf[wi]
				if !seen {
					p = len(posOf)
					posOf[wi] = p
					if _, ok := notes[p]; ok {
						matched++
					} else {
						newIdx[p] = p - matched
					}
				}
				if _, ok := notes[p]; ok {
					drop = append(drop, i)
				} else if ni := int64(newIdx[p]); ni != wi {
					// Close the gap: clients fill tool_calls[index] in an array.
					nd, _ = sjson.SetBytes(nd, fmt.Sprintf("choices.0.delta.tool_calls.%d.index", i), ni)
				}
			}
			if len(drop) > 0 && len(drop) == len(arr) {
				nd, _ = sjson.DeleteBytes(nd, "choices.0.delta.tool_calls")
				carries := len(gjson.GetBytes(nd, "choices.0.delta").Map()) > 0 ||
					gjson.GetBytes(nd, "choices.0.finish_reason").Type == gjson.String ||
					(gjson.GetBytes(nd, "usage").Exists() && gjson.GetBytes(nd, "usage").Type != gjson.Null)
				if !carries {
					continue
				}
			} else {
				for i := len(drop) - 1; i >= 0; i-- {
					nd, _ = sjson.DeleteBytes(nd, fmt.Sprintf("choices.0.delta.tool_calls.%d", drop[i]))
				}
			}
		}
		if c.Get("finish_reason").Type == gjson.String {
			writeNote()
			if matched > 0 && matched == len(posOf) {
				nd, _ = sjson.SetBytes(nd, "choices.0.finish_reason", "stop")
			}
		}
		if bytes.Equal(nd, d) {
			out.Write(ev)
		} else {
			out.Write(withData(ev, s, e, nd))
		}
	}
	writeNote()
	return out.Bytes(), matched
}
