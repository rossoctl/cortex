package content

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"
)

// THE SSE LAYER (#1921, part A1c). A streamed response sends its text in pieces: a secret can be
// cut across two or more deltas, and no delta alone holds it. So the deltas of each content block
// are put back together, the block's text is redacted whole, and each change is mapped back onto
// the deltas it came from:
//   - every event stays where it was, with its "event:" line, its framing and its bytes outside
//     the delta's text, so replay keeps the stream's chunk count and timing shape;
//   - a delta whose text holds no part of a secret is kept byte for byte;
//   - a marker goes into the first delta its secret touches, and the rest of the secret is
//     removed from the later deltas, which can become empty ("text":""): still a valid event.
//
// Blocks are told apart as the dialects do, and are never joined with each other. A block is
// scoped to its message: a new message_start (or response.created) starts new blocks.
//   - Anthropic: content_block_delta by "index": text_delta.text, thinking_delta.thinking,
//     input_json_delta.partial_json (the start event's content_block text or thinking first);
//   - OpenAI chat completions: per completion id and choice, delta.content, delta.refusal,
//     delta.reasoning_content and delta.reasoning (one block each), each tool call's
//     function.arguments by its index, and a legacy completion's choices[].text;
//   - the Responses API: each "*.delta" event's "delta" by its type, item_id, output_index,
//     content_index and summary_index;
//   - Gemini: each candidate's parts' text, its thought parts apart.
//
// Logprobs spell the text again, a token of a few characters at a time, so a per-line pass never
// sees a secret in them. A chat choice's logprobs.content (and .refusal) tokens, and a Responses
// delta's logprobs tokens, are blocks of their own, and so is each logprobs list a Responses event
// that is not a delta repeats whole (output_text.done, completed), and a legacy completion's
// logprobs.tokens. When a token changes, its "bytes" are written for the new text and its
// "top_logprobs" (alternatives that spell the old one) are emptied.
// Gemini's logprobsResult is not reassembled: only the per-line pass reads it.
//
// The reassembled fields are not the only text in a data line: a gateway can repeat the text in
// another field (reasoning_details), or a line can hold a field the shape does not name. So every
// data line also goes through the JSON layer on its own, with the reassembled fields blanked out,
// and every other line (a comment, "event:", "id:", trailing text) is redacted as text.
//
// A capture cut mid-line (the body capped at its size, or a stream that broke) ends in a data line
// that is not JSON. That last line is closed (closeJSON) and read as the event it was, so its
// delta joins its block and a secret across the cut is seen whole; a literal the cut left open is
// written back without a closing quote. One event's data spread over several "data:" lines is
// not joined: each line is read on its own.
//
// A tool call's arguments are JSON: the whole block is redacted by the JSON layer (keys as
// context), after closing what a cut-off stream left open; else as text. A signature_delta's
// signature is kept as it is: it is opaque, and not the user's secret. A thinking block that is
// redacted no longer matches its signature, so it cannot be sent back to the provider: such blocks
// are counted (SSEStats.ThinkingRedacted). A body with no "data:" line is redacted as text.

// SSEStats is what SSE found and did.
type SSEStats struct {
	Redacted Stats
	// Events is the number of data lines, Blocks the number of blocks reassembled.
	Events, Blocks int
	// ThinkingRedacted counts the thinking or reasoning blocks that were changed: their
	// signature no longer matches them.
	ThinkingRedacted int
	// Other counts the data lines that were JSON of no known delta shape (a message_start, an
	// unknown dialect's chunk), redacted on their own. Unassembled counts the data lines that
	// were not JSON, redacted as text.
	Other, Unassembled                int
	SkippedBinary, SkippedBinaryBytes int
	// CutOff is true when the body's last data line was cut mid-JSON (a capture capped at its
	// size, or a stream that broke) and was read closed, its deltas joined with their blocks.
	CutOff bool
	// Text is true when the body had no "data:" line and was redacted as text.
	Text bool
}

// blockKind is what a block's text is.
type blockKind int

const (
	kindText     blockKind = iota
	kindThinking           // thinking or reasoning: changing it breaks its signature
	kindJSON               // a tool call's arguments
)

// piece is one delta's text: the string literal body[start:end] (quotes included) of a data line,
// decoded, and the block it belongs to.
type piece struct {
	start, end int
	text       string
	block      string
	kind       blockKind
	choice     int // a chat choice's index, or -1
	// open is true for a literal the capture cut off: it ends at the line's end, with no closing
	// quote, and is written back without one.
	open bool
	// companions are the values that repeat the piece's text in another form: a logprob token's
	// bytes and its alternatives. When the piece changes, they are rewritten (pieceSplices).
	companions []companion
}

// companion is a value body[start:end] tied to a piece; bytes says it is the piece's text as an
// array of UTF-8 byte values, else it is emptied.
type companion struct {
	start, end int
	bytes      bool
}

// pieceSplices write text, a piece's new share of its block, back into the body: the literal (with
// no closing quote when the capture cut it off), and its companions, the bytes as the new text's
// and the alternatives emptied, since they spell the old text.
func pieceSplices(p piece, text string) []splice {
	lit := encodeJSONString(text)
	if p.open {
		lit = strings.TrimSuffix(lit, `"`)
	}
	out := []splice{{p.start, p.end, lit}}
	for _, c := range p.companions {
		v := "[]"
		if c.bytes {
			var b strings.Builder
			b.WriteByte('[')
			for i := 0; i < len(text); i++ {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteString(strconv.Itoa(int(text[i])))
			}
			b.WriteByte(']')
			v = b.String()
		}
		out = append(out, splice{c.start, c.end, v})
	}
	return out
}

// applySplices returns body with the splices applied. A splice inside one applied already is
// dropped: a companion rewritten whole holds the line pass's edits of its own strings.
func applySplices(body string, splices []splice) string {
	sort.SliceStable(splices, func(i, j int) bool { return splices[i].start < splices[j].start })
	var out strings.Builder
	out.Grow(len(body))
	last := 0
	for _, s := range splices {
		if s.start < last {
			continue
		}
		out.WriteString(body[last:s.start])
		out.WriteString(s.text)
		last = s.end
	}
	out.WriteString(body[last:])
	return out.String()
}

// placePieces returns ev's pieces at their place in the body (the payload starts at ps), each in
// its block: scoped to its message and, for a chat choice, to the choice's generation.
func placePieces(ev event, ps, msg int, choiceGen map[int]int) []piece {
	out := make([]piece, 0, len(ev.pieces))
	for _, p := range ev.pieces {
		p.start, p.end, p.block = ps+p.start, ps+p.end, strconv.Itoa(msg)+"/"+p.block
		if p.choice >= 0 {
			p.block += "/" + strconv.Itoa(choiceGen[p.choice])
		}
		if len(p.companions) > 0 {
			cs := make([]companion, len(p.companions))
			for i, c := range p.companions {
				cs[i] = companion{ps + c.start, ps + c.end, c.bytes}
			}
			p.companions = cs
		}
		out = append(out, p)
	}
	return out
}

// cutEvent reads a data line the capture cut mid-JSON (a body capped at its size, or a stream that
// broke): what closeJSON makes of it, classified, its offsets in doc. cut is where the payload's
// own bytes end in doc. ok is false when even the closed text is not JSON.
func cutEvent(payload string) (ev event, doc string, cut int, ok bool) {
	doc, cut = closeJSON(payload)
	if !json.Valid([]byte(doc)) {
		return event{}, "", 0, false
	}
	return classify(doc), doc, cut, true
}

// openCut moves a cut line's pieces from the closed text onto the payload, n bytes long, whose
// own bytes end at cut: a piece past the cut goes, one across it ends at the line's end and is
// open, and so is a companion across it.
func openCut(ev *event, cut, n int) {
	kept := ev.pieces[:0]
	for _, p := range ev.pieces {
		if p.start >= cut {
			continue
		}
		if p.end > cut {
			p.end, p.open = n, true
		}
		var cs []companion
		for _, c := range p.companions {
			if c.start < cut {
				c.end = min(c.end, n)
				if c.end > cut {
					c.end = n
				}
				cs = append(cs, c)
			}
		}
		p.companions = cs
		kept = append(kept, p)
	}
	ev.pieces = kept
	var prot [][2]int
	for _, sp := range ev.protect {
		if sp[0] < cut {
			prot = append(prot, [2]int{sp[0], min(sp[1], n)})
		}
	}
	ev.protect = prot
}

// clipToCut keeps the replacements of a closed text that touch the payload's own bytes, which end
// at cut, and ends one across the cut at n, the payload's length, without the closing quote the
// capture never held.
func clipToCut(reps []replacement, cut, n int) []replacement {
	out := reps[:0]
	for _, rp := range reps {
		if rp.start >= cut {
			continue
		}
		if rp.end > cut {
			rp.end, rp.text = n, strings.TrimSuffix(rp.text, `"`)
		}
		out = append(out, rp)
	}
	return out
}

// splice replaces body[start:end] by text.
type splice struct {
	start, end int
	text       string
}

// utf8BOM may start a body; the first line is read after it.
const utf8BOM = "\xef\xbb\xbf"

// SSE returns the event stream b with every secret in it replaced, and what was found. When
// nothing changed it returns b itself.
func (r *Redactor) SSE(b []byte) ([]byte, SSEStats) { return r.SSECut(b, false) }

// SSECut is SSE for a stream the caller knows was cut (a capture at its size cap, a stream that
// broke, which the capture records), when truncated is set. A body that ends without a line end
// is read as cut either way; one cut on an event's boundary ends with one, "\n\n", and only the
// caller can tell. In a cut stream each block's end is read as a clipped text's: a key cut short
// there is replaced too.
func (r *Redactor) SSECut(b []byte, truncated bool) ([]byte, SSEStats) {
	st := SSEStats{Redacted: Stats{}}
	body := string(b)
	var (
		pieces  []piece
		splices []splice
		msg     int // the message the next blocks belong to
		// choiceGen counts, per chat choice index, the choices that finished: a block of a
		// choice is scoped to one generation of it.
		choiceGen = map[int]int{}
	)
	ls := 0
	if strings.HasPrefix(body, utf8BOM) {
		ls = len(utf8BOM)
	}
	for ls < len(body) {
		// A line ends at "\n", "\r\n" or a lone "\r", as SSE allows.
		le, next := len(body), len(body)
		if j := strings.IndexAny(body[ls:], "\r\n"); j >= 0 {
			le, next = ls+j, ls+j+1
			if body[le] == '\r' && next < len(body) && body[next] == '\n' {
				next++
			}
		}
		line := body[ls:le]
		switch {
		case strings.HasPrefix(line, "data:"):
			st.Events++
			ps := ls + len("data:")
			if ps < ls+len(line) && body[ps] == ' ' {
				ps++
			}
			pe := ls + len(line)
			payload := body[ps:pe]
			if payload == "[DONE]" {
				msg++ // the end of a completion: the next one's blocks are new
				break
			}
			ev, doc, cut, cutOff := event{}, payload, len(payload), false
			switch {
			case json.Valid([]byte(payload)):
				ev = classify(payload)
			case next == len(body):
				// The body's last line, cut mid-JSON: the capture stopped at its size cap, or the
				// stream broke. Read as the event it was, closed, so the deltas before the cut
				// still join their blocks and a secret across the cut is seen whole.
				ev, doc, cut, cutOff = cutEvent(payload)
			}
			if !cutOff && !json.Valid([]byte(payload)) {
				st.Unassembled++
				if out, s := r.Bytes([]byte(payload)); len(s) > 0 {
					st.addAll(s)
					splices = append(splices, splice{ps, pe, string(out)})
				}
				break
			}
			if ev.newMessage {
				msg++
			}
			if !ev.known {
				st.Other++
			}
			// The rest of the line, with the reassembled and protected fields blanked out: read in
			// the closed text, before a cut line's pieces are moved to the line's end.
			reps := r.lineReplacements(doc, ev, &st)
			if cutOff {
				st.CutOff = true
				openCut(&ev, cut, len(payload))
				reps = clipToCut(reps, cut, len(payload))
			}
			pieces = append(pieces, placePieces(ev, ps, msg, choiceGen)...)
			for _, c := range ev.finished {
				choiceGen[c]++ // a finished choice: a later chunk for its index is a new block
			}
			for _, rp := range reps {
				splices = append(splices, splice{ps + rp.start, ps + rp.end, rp.text})
			}
		case line != "":
			if out, s := r.Bytes([]byte(line)); len(s) > 0 {
				st.addAll(s)
				splices = append(splices, splice{ls, ls + len(line), string(out)})
			}
		}
		ls = next
	}
	if st.Events == 0 {
		out, s := r.Bytes(b)
		st.Redacted, st.Text = s, true
		return out, st
	}
	// A body with no line end at its end was cut (a capture at its size cap, a stream that broke):
	// a block may stop mid-secret, whichever line the cut fell in.
	truncated = truncated || !strings.HasSuffix(body, "\n") && !strings.HasSuffix(body, "\r")
	splices = append(splices, r.redactBlocks(pieces, truncated, &st)...)
	if len(splices) == 0 {
		return b, st
	}
	return []byte(applySplices(body, splices)), st
}

func (st *SSEStats) merge(js JSONStats) {
	st.addAll(js.Redacted)
	st.SkippedBinary += js.SkippedBinary
	st.SkippedBinaryBytes += js.SkippedBinaryBytes
}

func (st *SSEStats) addAll(s Stats) {
	for k, v := range s {
		st.Redacted[k] += v
	}
}

// lineReplacements redacts a data line's JSON by the JSON layer, with the event's pieces and
// protected spans blanked out (the same length, so the offsets hold): those are redacted as blocks
// or kept.
func (r *Redactor) lineReplacements(payload string, ev event, st *SSEStats) []replacement {
	rest := payload
	if len(ev.pieces) > 0 || len(ev.protect) > 0 {
		b := []byte(payload)
		blank := func(s, e int) {
			for i := s + 1; i < e-1; i++ {
				b[i] = ' '
			}
		}
		for _, p := range ev.pieces {
			blank(p.start, p.end)
		}
		for _, sp := range ev.protect {
			blank(sp[0], sp[1])
		}
		rest = string(b)
	}
	js := JSONStats{Redacted: Stats{}}
	j := jsonScan{r: r, st: &js}
	reps := j.replacements(rest, 0, nil)
	st.merge(js)
	return reps
}

// event is what classify found in a data line: its delta pieces (offsets in the line), the
// literals kept as they are (a signature), whether it is a delta shape it knows, and whether it
// starts a new message.
type event struct {
	pieces     []piece
	protect    [][2]int
	known      bool
	newMessage bool
	finished   []int // the chat choices this chunk finishes (a finish_reason)
}

// sseData is the part of a data line's JSON that says which delta shape it is.
type sseData struct {
	Type         string `json:"type"`
	ID           string `json:"id"`
	Index        *int   `json:"index"`
	ItemID       string `json:"item_id"`
	OutputIndex  *int   `json:"output_index"`
	ContentIndex *int   `json:"content_index"`
	SummaryIndex *int   `json:"summary_index"`
	Delta        struct {
		Type string `json:"type"`
	} `json:"delta"`
	ContentBlock struct {
		Type string `json:"type"`
	} `json:"content_block"`
	// Logprobs is the Responses API's per-delta logprobs; a chat choice has its own.
	Logprobs partList `json:"logprobs"`
	Choices  []struct {
		Index        int     `json:"index"`
		FinishReason *string `json:"finish_reason"`
		Logprobs     struct {
			Content partList `json:"content"`
			Refusal partList `json:"refusal"`
			// Tokens is a legacy completion's (/v1/completions): strings, with top_logprobs
			// beside them, one object of alternatives per token.
			Tokens partList `json:"tokens"`
		} `json:"logprobs"`
		Delta struct {
			ToolCalls []struct {
				Index int `json:"index"`
			} `json:"tool_calls"`
			Content          partList `json:"content"`
			ReasoningDetails partList `json:"reasoning_details"`
		} `json:"delta"`
	} `json:"choices"`
	Candidates []struct {
		Index   *int `json:"index"`
		Content struct {
			Parts []struct {
				Thought bool `json:"thought"`
			} `json:"parts"`
		} `json:"content"`
	} `json:"candidates"`
}

// partList is a field that may be an array of parts: its length, or 0 when it is a string, a
// number or anything else.
type partList []json.RawMessage

func (p *partList) UnmarshalJSON(b []byte) error {
	var parts []json.RawMessage
	if json.Unmarshal(b, &parts) == nil {
		*p = parts
	}
	return nil
}

// classify finds the delta texts in a data line's valid JSON.
func classify(payload string) event {
	var d sseData
	// The delta field is a string in the Responses API and an object in the others; a type
	// mismatch is an error for that field only, so the error is not looked at.
	_ = json.Unmarshal([]byte(payload), &d)
	var lits map[string][2]int
	var ev event
	at := func(path []any, block string, kind blockKind) {
		if lits == nil {
			lits = literalPaths(payload)
		}
		if sp, ok := lits[pathKey(path...)]; ok {
			ev.pieces = append(ev.pieces, piece{start: sp[0], end: sp[1],
				text: decodeJSONString(payload[sp[0]+1 : sp[1]-1]), block: block, kind: kind, choice: -1})
		}
	}
	idx := func(p *int) string {
		if p == nil {
			return "-"
		}
		return strconv.Itoa(*p)
	}
	// logprob is one logprobs entry at entry: its token is a piece of block, and its bytes and
	// alternatives (top_logprobs) are the piece's companions, which spell the same text.
	logprob := func(entry []any, block string) {
		n := len(ev.pieces)
		at(append(append([]any(nil), entry...), "token"), block, kindText)
		if len(ev.pieces) == n {
			return
		}
		p := &ev.pieces[n]
		if sp, ok := lits[pathKey(append(append([]any(nil), entry...), "bytes")...)]; ok {
			p.companions = append(p.companions, companion{sp[0], sp[1], true})
		}
		if sp, ok := lits[pathKey(append(append([]any(nil), entry...), "top_logprobs")...)]; ok {
			p.companions = append(p.companions, companion{sp[0], sp[1], false})
		}
	}
	// A Responses event that is not a delta repeats the logprobs whole: output_text.done at its
	// top, content_part.done in its part, output_item.done in its item's content, completed in its
	// response's output. Each list is a block of its own, as the deltas' are.
	if strings.HasPrefix(d.Type, "response.") && !strings.HasSuffix(d.Type, ".delta") {
		for _, path := range logprobLists(payload) {
			block := "r/" + d.Type + "/" + d.ItemID + "/" + idx(d.OutputIndex) + "/" + idx(d.ContentIndex) + pathKey(path.at...)
			for m := 0; m < path.n; m++ {
				logprob(append(append([]any(nil), path.at...), m), block)
			}
		}
	}
	switch {
	case d.Type == "message_start" || d.Type == "response.created" || d.Type == "message_stop" ||
		d.Type == "response.completed":
		// A message's start or end: the blocks after it are a new message's, even when the next
		// message has no start event.
		ev.newMessage = true
	case d.Type == "content_block_delta" && d.Index != nil:
		ev.known = true
		block := "a/" + idx(d.Index)
		switch d.Delta.Type {
		case "text_delta":
			at([]any{"delta", "text"}, block, kindText)
		case "thinking_delta":
			at([]any{"delta", "thinking"}, block, kindThinking)
		case "input_json_delta":
			at([]any{"delta", "partial_json"}, block, kindJSON)
		case "signature_delta":
			if lits == nil {
				lits = literalPaths(payload)
			}
			if sp, ok := lits[pathKey("delta", "signature")]; ok {
				ev.protect = append(ev.protect, sp)
			}
		}
	case d.Type == "content_block_start" && d.Index != nil:
		ev.known = true
		block := "a/" + idx(d.Index)
		switch d.ContentBlock.Type {
		case "text":
			at([]any{"content_block", "text"}, block, kindText)
		case "thinking":
			at([]any{"content_block", "thinking"}, block, kindThinking)
		}
	case strings.HasPrefix(d.Type, "response.") && strings.HasSuffix(d.Type, ".delta"):
		ev.known = true
		kind := kindText
		switch {
		case strings.Contains(d.Type, "arguments"):
			kind = kindJSON
		case strings.Contains(d.Type, "reasoning"):
			kind = kindThinking
		}
		block := "r/" + d.Type + "/" + d.ItemID + "/" + idx(d.OutputIndex) + "/" + idx(d.ContentIndex) + "/" + idx(d.SummaryIndex)
		at([]any{"delta"}, block, kind)
		// The delta's logprobs spell its text again, a token at a time: a block of their own.
		for m := range d.Logprobs {
			logprob([]any{"logprobs", m}, block+"/logprobs")
		}
	case len(d.Choices) > 0:
		ev.known = true
		// The choice index tells a body's completions apart, and messages scope the blocks: the
		// completion id is not part of the key, since gateways send it on some chunks only.
		for k, c := range d.Choices {
			first := len(ev.pieces)
			ch := "c/" + strconv.Itoa(c.Index) + "/"
			at([]any{"choices", k, "delta", "content"}, ch+"content", kindText)
			at([]any{"choices", k, "delta", "refusal"}, ch+"refusal", kindText)
			at([]any{"choices", k, "delta", "reasoning_content"}, ch+"reasoning_content", kindThinking)
			at([]any{"choices", k, "delta", "reasoning"}, ch+"reasoning", kindThinking)
			at([]any{"choices", k, "delta", "audio", "transcript"}, ch+"transcript", kindText)
			at([]any{"choices", k, "delta", "function_call", "arguments"}, ch+"function_call", kindJSON)
			at([]any{"choices", k, "text"}, ch+"text", kindText)
			for m, tc := range c.Delta.ToolCalls {
				at([]any{"choices", k, "delta", "tool_calls", m, "function", "arguments"}, ch+"tool/"+strconv.Itoa(tc.Index), kindJSON)
			}
			// Content sent as an array of parts (Mistral), and a gateway's reasoning_details.
			for m := 0; m < len(c.Delta.Content); m++ {
				at([]any{"choices", k, "delta", "content", m, "text"}, ch+"content", kindText)
			}
			for m, raw := range c.Delta.ReasoningDetails {
				// By the item's own index when it has one: an encrypted item before it shifts
				// the array position.
				var item struct {
					Index *int `json:"index"`
				}
				pos := strconv.Itoa(m)
				if json.Unmarshal(raw, &item) == nil && item.Index != nil {
					pos = "i" + strconv.Itoa(*item.Index)
				}
				at([]any{"choices", k, "delta", "reasoning_details", m, "text"}, ch+"reasoning_details/"+pos, kindThinking)
			}
			// The logprobs spell the choice's content (and refusal) again, a token at a time: a
			// per-line pass cannot see a secret split over tokens, so they are blocks of their own.
			for m := range c.Logprobs.Content {
				logprob([]any{"choices", k, "logprobs", "content", m}, ch+"logprobs")
			}
			for m := range c.Logprobs.Refusal {
				logprob([]any{"choices", k, "logprobs", "refusal", m}, ch+"logprobs_refusal")
			}
			// A legacy completion's tokens are strings; their alternatives are one array beside
			// them, emptied whole when any token changes.
			for m := range c.Logprobs.Tokens {
				n := len(ev.pieces)
				at([]any{"choices", k, "logprobs", "tokens", m}, ch+"logprobs_tokens", kindText)
				if len(ev.pieces) > n {
					if sp, ok := lits[pathKey("choices", k, "logprobs", "top_logprobs")]; ok {
						ev.pieces[n].companions = append(ev.pieces[n].companions, companion{sp[0], sp[1], false})
					}
				}
			}
			for i := first; i < len(ev.pieces); i++ {
				ev.pieces[i].choice = c.Index
			}
			// A finish_reason ends the choice (the providers send it on the last chunk only; a
			// gateway that set it on every chunk would get no reassembly, but every chunk still
			// redacted on its own).
			if c.FinishReason != nil && *c.FinishReason != "" {
				ev.finished = append(ev.finished, c.Index)
			}
		}
	case len(d.Candidates) > 0:
		ev.known = true
		for k, c := range d.Candidates {
			cand := "g/" + strconv.Itoa(k)
			if c.Index != nil {
				cand = "g/" + strconv.Itoa(*c.Index)
			}
			for m, p := range c.Content.Parts {
				if p.Thought {
					at([]any{"candidates", k, "content", "parts", m, "text"}, cand+"/thought", kindThinking)
				} else {
					at([]any{"candidates", k, "content", "parts", m, "text"}, cand+"/text", kindText)
				}
			}
		}
	}
	return ev
}

// logprobList is a "logprobs" array of n entries, at path at.
type logprobList struct {
	at []any
	n  int
}

// logprobLists finds the "logprobs" arrays of a JSON document, down to where literalPaths still
// records an entry's token and its top_logprobs.
func logprobLists(doc string) []logprobList {
	var v any
	if json.Unmarshal([]byte(doc), &v) != nil {
		return nil
	}
	var out []logprobList
	var walk func(v any, path []any)
	walk = func(v any, path []any) {
		if len(path) >= maxDeltaDepth-3 {
			return
		}
		switch x := v.(type) {
		case map[string]any:
			keys := make([]string, 0, len(x))
			for k := range x {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				p := append(append([]any(nil), path...), k)
				if a, ok := x[k].([]any); ok && k == "logprobs" {
					out = append(out, logprobList{p, len(a)})
					continue
				}
				walk(x[k], p)
			}
		case []any:
			for i, c := range x {
				walk(c, append(append([]any(nil), path...), i))
			}
		}
	}
	walk(v, nil)
	return out
}

// pathKey is a path's key in literalPaths: "/" before each element, each object key quoted, each
// array position bare, so a key that holds a "." or a digit cannot pass for another path.
func pathKey(elems ...any) string {
	var b strings.Builder
	for _, e := range elems {
		b.WriteByte('/')
		switch e := e.(type) {
		case string:
			b.WriteString(strconv.Quote(e))
		case int:
			b.WriteString(strconv.Itoa(e))
		}
	}
	return b.String()
}

// redactBlocks joins the pieces of each block, redacts the joined text, and returns the splices
// that put each piece's share of the result back into its delta. When the body was truncated, each
// block's end is read as a clipped text's too (cutKeyEnd): the cut may have stopped any of them.
func (r *Redactor) redactBlocks(pieces []piece, truncated bool, st *SSEStats) []splice {
	byBlock := map[string][]int{}
	var order []string
	for i, p := range pieces {
		if _, ok := byBlock[p.block]; !ok {
			order = append(order, p.block)
		}
		byBlock[p.block] = append(byBlock[p.block], i)
	}
	var out []splice
	for _, name := range order {
		idx := byBlock[name]
		st.Blocks++
		var b strings.Builder
		offs := make([]int, len(idx)+1)
		for k, i := range idx {
			offs[k] = b.Len()
			b.WriteString(pieces[i].text)
		}
		offs[len(idx)] = b.Len()
		joined := b.String()
		kind := pieces[idx[0]].kind
		reps := r.blockReplacements(joined, kind, offs, st)
		if truncated {
			reps = cutKeyEnd(joined, reps, st)
		}
		if len(reps) == 0 {
			continue
		}
		if kind == kindThinking {
			st.ThinkingRedacted++
		}
		ri := 0 // the replacements are sorted, and so are the pieces: one pass over both
		for k, i := range idx {
			for ri < len(reps) && reps[ri].end <= offs[k] {
				ri++
			}
			if text, changed := share(joined, offs[k], offs[k+1], reps[ri:]); changed {
				out = append(out, pieceSplices(pieces[i], text)...)
			}
		}
	}
	return out
}

// cutKeyEnd adds to the replacements of a block in a truncated body (sorted, none overlapping) the one for a secret
// the capture cut short of its rule at the block's end ("ghp_" and a few letters), as RedactCutKey
// reads it, unless a replacement already reaches into it.
func cutKeyEnd(joined string, reps []replacement, st *SSEStats) []replacement {
	start, cat, ok := cutKeyAt(joined)
	if !ok || len(reps) > 0 && reps[len(reps)-1].end > start {
		return reps
	}
	st.Redacted[cat]++
	return append(reps, replacement{start, len(joined), marker(cat)})
}

// blockReplacements redacts a block's joined text, with two passes whose results are merged:
//   - the JSON layer, with keys as context, when the text is a JSON document: a tool call's
//     arguments (closed first, when a cut-off stream left them open) or a model's JSON reply,
//     read as a per-line pass would read it; or else, any delta that is a JSON document on its
//     own;
//   - the text rules, on the whole joined text: they find what the JSON layer leaves alone (a
//     secret used as a key) and everything in a block that is not JSON. Where both found
//     something, the JSON layer's replacement is kept.
//
// The replacements are sorted and do not overlap, and none ends past the joined text. The
// redactions are counted from the markers kept, so nothing dropped is counted. offs are the
// pieces' starts, and the end.
func (r *Redactor) blockReplacements(joined string, kind blockKind, offs []int, st *SSEStats) []replacement {
	var jsonReps []replacement
	if looksLikeJSONContainer(joined) {
		doc, cut := joined, len(joined)
		if kind == kindJSON && !json.Valid([]byte(doc)) {
			doc, cut = closeJSON(joined)
		}
		if json.Valid([]byte(doc)) {
			jsonReps = r.jsonReplacements(doc, cut, len(joined), 0, st)
		}
	}
	if jsonReps == nil && len(offs) > 2 { // a piece may be a JSON document of its own
		for k := 0; k+1 < len(offs); k++ {
			if p := joined[offs[k]:offs[k+1]]; looksLikeJSONContainer(p) && json.Valid([]byte(p)) {
				jsonReps = append(jsonReps, r.jsonReplacements(p, len(p), len(p), offs[k], st)...)
			}
		}
	}
	edits := r.Find(joined, Context{})
	textReps := make([]replacement, len(edits))
	for i, e := range edits {
		textReps[i] = replacement{e.Start, e.End, marker(e.Cat)}
	}
	reps := r.mergeReplacements(joined, jsonReps, textReps)
	// The markers the block's replacements add: a marker already in the text they replace is not
	// new. Counted for the block alone, so one block's old markers never cancel another's.
	local := Stats{}
	for _, rp := range reps {
		countMarkers(rp.text, local, 1)
		countMarkers(joined[rp.start:rp.end], local, -1)
	}
	for k, v := range local {
		if v > 0 {
			st.Redacted[k] += v
		}
	}
	return reps
}

// mergeReplacements returns primary with every replacement of secondary that overlaps none of
// it, sorted. Both are sorted and each is free of overlaps; one pass over both.
//
// A primary replacement that secondary ones overlap keeps what they found too: the JSON layer
// replaced a whole literal and the text rules, reading the original bytes, found secrets in it
// that it missed (a secret used as a key inside JSON in a string, or one the literal's own context
// gave away). Each secret string the text rules found there, raw or decoded, is replaced by its
// marker in the primary's text, which is then read by the text rules again. A literal that would
// not stay a valid JSON string is replaced whole.
func (r *Redactor) mergeReplacements(joined string, primary, secondary []replacement) []replacement {
	if len(primary) == 0 {
		return secondary
	}
	out := append([]replacement(nil), primary...)
	found := make([][]replacement, len(primary)) // the secondary edits each primary absorbed
	i := 0
	for _, s := range secondary {
		for i < len(primary) && primary[i].end <= s.start {
			i++
		}
		if i < len(primary) && primary[i].start < s.end {
			for j := i; j < len(primary) && primary[j].start < s.end; j++ {
				found[j] = append(found[j], s)
			}
			continue
		}
		out = append(out, s)
	}
	for k, fs := range found {
		if len(fs) == 0 {
			continue
		}
		p := primary[k]
		// All the secret strings at once, each once: one pass over the literal, however many
		// secrets it holds (a streamed log file of tokens).
		var pairs []string
		seen := map[string]bool{}
		for _, s := range fs {
			sec := joined[max(s.start, p.start):min(s.end, p.end)]
			for _, form := range []string{sec, decodeJSONString(sec)} {
				if len(form) >= 4 && !seen[form] {
					seen[form] = true
					pairs = append(pairs, form, s.text)
				}
			}
		}
		txt := p.text
		if len(pairs) > 0 {
			txt = strings.NewReplacer(pairs...).Replace(txt)
		}
		txt = Apply(txt, r.Find(txt, Context{}))
		if strings.HasPrefix(p.text, `"`) {
			// A literal cut off by the stream has no closing quote (jsonReplacements): it is
			// checked, and replaced if need be, as it is.
			closed := len(p.text) > 1 && strings.HasSuffix(p.text, `"`)
			check, end := txt, `"`
			if !closed {
				check, end = txt+`"`, ""
			}
			if !json.Valid([]byte(check)) {
				txt = `"` + fs[0].text + end
			}
		}
		out[k].text = txt
	}
	sort.Slice(out, func(a, b int) bool { return out[a].start < out[b].start })
	return out
}

// countMarkers adds sign for each marker in text to st, by category.
func countMarkers(text string, st Stats, sign int) {
	for {
		i := strings.Index(text, "[REDACTED:")
		if i < 0 {
			return
		}
		text = text[i+len("[REDACTED:"):]
		j := strings.IndexByte(text, ']')
		if j < 0 {
			return
		}
		st[text[:j]] += sign
		text = text[j+1:]
	}
}

// jsonReplacements are the JSON layer's replacements in doc, shifted by base. doc may be a cut-off
// text closed by closeJSON: its own bytes end at cut, and it was n bytes long. A replacement past
// the cut is dropped; one across it (a string the stream cut off) ends at n, with its marker but
// without the closing quote the stream never sent. The skipped binary is counted here; the
// redactions are counted by the caller, from the replacements it keeps.
func (r *Redactor) jsonReplacements(doc string, cut, n, base int, st *SSEStats) []replacement {
	js := JSONStats{Redacted: Stats{}}
	j := jsonScan{r: r, st: &js}
	reps := j.replacements(doc, 0, nil)
	st.SkippedBinary += js.SkippedBinary
	st.SkippedBinaryBytes += js.SkippedBinaryBytes
	var out []replacement
	for _, rp := range reps {
		if rp.start >= cut {
			continue
		}
		if rp.end > cut {
			rp.end, rp.text = n, strings.TrimSuffix(rp.text, `"`)
		}
		rp.start, rp.end = rp.start+base, rp.end+base
		out = append(out, rp)
	}
	return out
}

// closeJSON closes what a cut-off JSON document left open: an unterminated string (and a dangling
// backslash in it), a key waiting for its value, a trailing comma, and the open objects and
// arrays. It returns the closed text, and where the original's bytes end in it (one before the
// end of the original, when a dangling backslash was dropped). The result may still be invalid;
// the caller checks.
func closeJSON(s string) (string, int) {
	var stack []byte
	inString, escaped := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inString && escaped:
			escaped = false
		case inString && c == '\\':
			escaped = true
		case inString && c == '"':
			inString = false
		case inString:
		case c == '"':
			inString = true
		case c == '{' || c == '[':
			stack = append(stack, c)
		case (c == '}' || c == ']') && len(stack) > 0:
			stack = stack[:len(stack)-1]
		}
	}
	out, cut := s, len(s)
	if inString {
		switch {
		case escaped:
			out, cut = out[:len(out)-1], len(s)-1
		default:
			// A "\u" escape cut before its four hex digits is dropped too: one that starts in the
			// last five bytes cannot be whole.
			if j := strings.LastIndex(s[max(0, len(s)-5):], `\u`); j >= 0 {
				if j += max(0, len(s)-5); oddBackslashesBefore(s, j+1) {
					out, cut = s[:j], j
				}
			}
		}
		out += `"`
	}
	var cl strings.Builder // the closers, built once: a deep nesting is not copied per level
	for i := len(stack) - 1; i >= 0; i-- {
		if stack[i] == '{' {
			cl.WriteByte('}')
		} else {
			cl.WriteByte(']')
		}
	}
	closers := cl.String()
	// The cut may fall after a key, inside true/false/null or a number (a logprob's "-0."), or after a
	// ":" or ",". A few closings are tried, in order, and the first that makes valid JSON is
	// taken. Each is one check over the text.
	t := strings.TrimRight(out, " \t\r\n")
	half := strings.TrimRight(t, "abcdefghijklmnopqrstuvwxyz") // a half-typed true/false/null
	num := strings.TrimRight(t, "0123456789+-.eE")             // a number cut before it could end: "-", "-0.", "1e-"
	for _, try := range []func() string{                       // built one at a time: most streams need only the first
		func() string { return t + closers },
		func() string { return t + ":null" + closers }, // a key waiting for its value
		func() string { return strings.TrimSuffix(t, ",") + closers },
		func() string { return t + "null" + closers }, // after ":"
		func() string { return half + "null" + closers },
		func() string { return strings.TrimSuffix(half, ",") + closers },
		func() string { return num + "null" + closers },
	} {
		if doc := try(); json.Valid([]byte(doc)) {
			return doc, min(cut, len(doc))
		}
	}
	return t + closers, cut
}

// oddBackslashesBefore reports whether an odd number of backslashes come right before s[i].
func oddBackslashesBefore(s string, i int) bool {
	n := 0
	for j := i - 1; j >= 0 && s[j] == '\\'; j-- {
		n++
	}
	return n%2 == 1
}

// share returns the piece joined[a:b] with the replacements applied: a replacement that starts
// in the piece is written whole there, and the part of one that started in an earlier piece is
// left out. reps are sorted, starting with the first that ends after a.
func share(joined string, a, b int, reps []replacement) (string, bool) {
	var out strings.Builder
	pos, changed := a, false
	for _, r := range reps {
		if r.start >= b {
			break
		}
		if r.end <= a {
			continue
		}
		if r.start >= a {
			out.WriteString(joined[pos:r.start])
			out.WriteString(r.text)
		}
		pos = min(max(r.end, pos), b)
		changed = true
	}
	if !changed {
		return "", false
	}
	out.WriteString(joined[pos:b])
	return out.String(), true
}

// deltaFields are the last keys of the paths classify asks for; maxDeltaDepth is the deepest of
// those paths. literalPaths records nothing else, so a wide or deeply nested line (a function
// call's arguments, nested at a prompt's choosing) costs no more than reading it.
var deltaFields = set("text", "thinking", "partial_json", "signature", "delta", "content", "refusal",
	"reasoning_content", "reasoning", "arguments", "transcript", "token")

// spanFields are the keys whose value literalPaths records whole, whatever it is: a logprob's bytes
// and its alternatives, the companions of its token.
var spanFields = set("bytes", "top_logprobs")

// elemFields are the keys of the string arrays whose elements literalPaths records: a legacy
// completion's logprobs tokens.
var elemFields = set("tokens")

// A response.completed's logprob entry is 8 deep (response, output, i, content, j, logprobs, m),
// its top_logprobs one more.
const maxDeltaDepth = 9

// literalPaths returns the string literals of a valid JSON document whose path (pathKey) classify
// may ask for, each as its span [start, end) with quotes. Of duplicate keys, the last is kept, as
// encoding/json does; the others are still redacted by the line's JSON pass. Each container's
// path is built once, from its parent's, and only down to maxDeltaDepth.
func literalPaths(doc string) map[string][2]int {
	type frame struct {
		obj    bool
		prefix string // the container's pathKey; "" deeper than maxDeltaDepth
		n      int
		// record is the container's own pathKey when it is a spanFields value, and start where it
		// starts: its whole span is recorded when it closes.
		record string
		start  int
		// strs is true for an array of strings literalPaths records (elemFields): each element
		// at its index.
		strs bool
	}
	out := map[string][2]int{}
	var stack []frame
	key, expectKey := "", false
	// elem is the path element of the value that starts now in the top container.
	elem := func() string {
		t := &stack[len(stack)-1]
		if t.obj {
			return strconv.Quote(key)
		}
		return strconv.Itoa(t.n)
	}
	for i := 0; i < len(doc); {
		switch c := doc[i]; c {
		case ' ', '\t', '\n', '\r', ':':
			i++
		case ',':
			if t := &stack[len(stack)-1]; t.obj {
				expectKey = true
			} else {
				t.n++
			}
			i++
		case '{', '[':
			prefix, record, strs := "", "", false
			if d := len(stack); d > 0 && d < maxDeltaDepth {
				if p := stack[d-1].prefix; p != "" || d == 1 {
					prefix = p + "/" + elem()
					if stack[d-1].obj && spanFields[key] {
						record = prefix
					}
					strs = c == '[' && stack[d-1].obj && elemFields[key]
				}
			}
			stack = append(stack, frame{obj: c == '{', prefix: prefix, record: record, start: i, strs: strs})
			expectKey = c == '{'
			i++
		case '}', ']':
			if t := stack[len(stack)-1]; t.record != "" {
				out[t.record] = [2]int{t.start, i + 1}
			}
			stack = stack[:len(stack)-1]
			expectKey = false
			i++
		case '"':
			end := stringEnd(doc, i)
			if expectKey {
				key, expectKey = decodeJSONString(doc[i+1:end-1]), false
			} else if d := len(stack); d > 0 && d <= maxDeltaDepth && stack[d-1].obj && deltaFields[key] &&
				(stack[d-1].prefix != "" || d == 1) {
				out[stack[d-1].prefix+"/"+strconv.Quote(key)] = [2]int{i, end}
			} else if d := len(stack); d > 0 && stack[d-1].strs {
				out[stack[d-1].prefix+"/"+strconv.Itoa(stack[d-1].n)] = [2]int{i, end}
			}
			i = end
		default:
			for i < len(doc) && strings.IndexByte(",}] \t\n\r", doc[i]) < 0 {
				i++
			}
		}
	}
	return out
}
