package contentexport

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/redact/content"
	"github.com/rossoctl/cortex/core/session/archive"
	"github.com/rossoctl/cortex/core/sessionexport"
)

// Line is one wire line: one model call, in Inference-Perf's wire_trace_converter input shape
// (C6), with Cortex's own fields under Cortex (C7), which Inference-Perf ignores.
type Line struct {
	Path string `json:"path,omitempty"`
	// Request is the forwarded request body, as a JSON value (a string when it is not JSON).
	Request json.RawMessage `json:"request"`
	// Response is the response body as a JSON value, or the SSE text exactly as the upstream
	// sent it, as a string.
	Response  json.RawMessage   `json:"response"`
	Status    int               `json:"status,omitempty"`
	StartUnix float64           `json:"start_unix"`
	TotalMs   int64             `json:"total_ms,omitempty"`
	Model     string            `json:"model,omitempty"`
	Headers   map[string]string `json:"headers"`
	Wire      string            `json:"wire,omitempty"`
	Cortex    Cortex            `json:"cortex"`

	labels map[string]bool // what the label checks found (labels.go); written as Cortex.Labels
}

// Cortex is a line's Cortex fields, named as the content-free records name them (#1810).
type Cortex struct {
	// Seq is the seq of the call's request record.
	Seq uint64 `json:"seq"`
	// ResponseSeq is the seq of the call's response record: the number the content-free export's
	// toolCall records give this call's tool calls as callSeq, so a tool call that export has
	// keeps the same session id, seq and callIndex in both. Absent when the call has no response record
	// (aborted, or failed before one was recorded). Seqs start at 1, so 0 is never a real one.
	ResponseSeq uint64 `json:"responseSeq,omitempty"`
	// Prompt is the number of the human instruction this call serves, as the session API's
	// timeline numbers its prompts (Turn.Prompt, from 1): a prompt's tool loop, subagents and
	// retries share it. Counted over the calls the export read: with since, or in a session cut
	// at maxEvents, from the first prompt kept; the session API's timeline reads fewer events
	// (50,000), so past that the two count from different starts. Absent for a call before the
	// first prompt, a suggestion-mode or side call, and a client whose prompts are not derived
	// (only Claude Code's are).
	Prompt           int    `json:"promptIndex,omitempty"`
	TtfbMs           int64  `json:"ttfbMs,omitempty"`
	AgentRole        string `json:"agentRole,omitempty"`
	Client           string `json:"client,omitempty"`
	InputTokens      int    `json:"inputTokens,omitempty"`
	OutputTokens     int    `json:"outputTokens,omitempty"`
	CacheReadTokens  int    `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens int    `json:"cacheWriteTokens,omitempty"`
	ReasoningTokens  int    `json:"reasoningTokens,omitempty"`
	// ToolCalls are the calls this line's response asked for, from toolpair (C14).
	ToolCalls []ToolCall `json:"toolCalls,omitempty"`
	// Redactions counts what was redacted in this line, by category, and the binary skipped
	// unread (skipped_binary); never the values. Absent for a raw export.
	Redactions map[string]int `json:"redactions,omitempty"`
	// RedactedThinking marks the thinking blocks a redaction changed (C17a): their signatures
	// no longer match, so a replay must drop them before resending this call to Anthropic.
	RedactedThinking *RedactedThinking `json:"redactedThinking,omitempty"`
	// Capture marks a call whose content is not all here (C24): "missing" (no capture),
	// "missing-response" (the request's only), "undecodable" (an encoding not read).
	Capture string `json:"capture,omitempty"`
	// ResponseTruncated is true when the response was captured cut short.
	ResponseTruncated bool `json:"responseTruncated,omitempty"`
	// Raw is true when the line was exported unredacted (C18).
	Raw bool `json:"raw,omitempty"`
	// Labels are the call's labels (labels.go): "confidential-marker", "client-name", "imported",
	// "truncated". Never what matched. Absent when none applies.
	Labels []string `json:"labels,omitempty"`
	// Host is where the call's bytes went, as recorded, as the content-free export's host is
	// (sessionexport.Record.Host): control characters out, length capped, and NOT REDACTED, in a
	// redacted export too, so a receiver can check it against its own list of gateways. Within
	// one export, a body's pseudonym for that same host can therefore be read as it. Absent when
	// the call has none, and for an imported call, whose traffic Cortex never saw.
	Host string `json:"host,omitempty"`
}

// RedactedThinking says which thinking blocks a redaction changed: in the request, by their
// position ("messages.3.content.0"); in the response, how many.
type RedactedThinking struct {
	Request  []string `json:"request,omitempty"`
	Response int      `json:"response,omitempty"`
}

// ToolCall is one tool call a response asked for, as toolpair pairs it. StartedAt and IsError
// are named, and mean, as on the content-free export's toolCall records.
type ToolCall struct {
	CallIndex int    `json:"callIndex"`
	Tool      string `json:"tool"`
	// StartedAt is when the call began: the end of the response that asked for it, so every call
	// has one, also one that never ended. UTC.
	StartedAt  time.Time `json:"startedAt"`
	DurationMs int64     `json:"durationMs,omitempty"`
	EndReason  string    `json:"endReason"`
	// IsError is whether the call's result said it was an error (tool_result is_error); false,
	// and absent, when there was no result.
	IsError bool `json:"isError,omitempty"`
}

// buildLine makes the wire line of the model call whose request event is req.
func buildLine(a *archive.Archive, id string, req, resp *model.SessionEvent, asked map[uint64][]ToolCall,
	f Filter, red *content.Redactor, ps *pseudonyms, st *Stats) (Line, error) {
	rec := sessionexport.FromEvent(req, id)
	if resp != nil {
		rec = sessionexport.FromEvent(resp, id)
	}
	line := Line{
		Path:      req.HTTPPath,
		Request:   json.RawMessage(`null`),
		Response:  json.RawMessage(`null`),
		Status:    rec.StatusCode,
		StartUnix: float64(req.At.UnixNano()) / 1e9,
		TotalMs:   rec.DurationMs,
		Model:     rec.Model,
		Headers:   map[string]string{"session_id": id},
		Cortex: Cortex{
			Seq: req.Seq, TtfbMs: rec.TtfbMs, AgentRole: rec.AgentRole, Client: rec.Client,
			InputTokens: rec.InputTokens, OutputTokens: rec.OutputTokens, CacheReadTokens: rec.CacheReadTokens,
			CacheWriteTokens: rec.CacheWriteTokens, ReasoningTokens: rec.ReasoningTokens, Raw: f.Raw,
		},
	}
	if strings.HasSuffix(req.HTTPPath, "/messages") {
		line.Wire = "anthropic"
	}
	// The labels, from the content as recorded (labels.go).
	line.labels = map[string]bool{}
	if req.Imported() {
		line.labels[LabelImported] = true // read from a transcript on disk, not traffic Cortex saw
	} else {
		// The host is recorded, never judged: an imported call has none to give, whatever its
		// event says, since Cortex never saw its traffic.
		line.Cortex.Host = sessionexport.FromEvent(req, id).Host
		ps.lab.host(line.Cortex.Host, line.labels) // a line without its content too
	}
	// The path and the model id are redacted too: a key in a query string, a cloud project or
	// account id, a user's name in a proxy's path (identity.applyMeta).
	meta := content.Stats{}
	if !f.Raw {
		for _, s := range []*string{&line.Path, &line.Model} {
			if out, st := red.String(*s); len(st) > 0 {
				*s = out
				addStats(meta, st)
			}
		}
		if ps.idn != nil {
			line.Path = ps.idn.applyMeta(line.Path, meta)
			line.Model = ps.idn.applyMeta(line.Model, meta)
		}
	}
	if resp != nil {
		line.Cortex.ResponseSeq = resp.Seq
		line.Cortex.ToolCalls = asked[resp.Seq]
		if !f.Raw && len(line.Cortex.ToolCalls) > 0 {
			// A tool's name is redacted as the body's copy of it is (toolnames.go): an MCP server
			// named for a user, a host or a term, or with a token in it, would otherwise be
			// hidden in the body and kept in toolCalls (from the hostile review).
			calls := make([]ToolCall, len(line.Cortex.ToolCalls))
			copy(calls, line.Cortex.ToolCalls)
			for i := range calls {
				calls[i].Tool = toolName(calls[i].Tool, red, ps, meta)
			}
			line.Cortex.ToolCalls = calls
		}
	}
	capture, ok, err := a.Capture(id, req.Seq)
	if err != nil || !ok || capture == nil {
		// Never left out (C24): a capture dropped for the budget, an imported event, or one that
		// cannot be rebuilt exactly is a marked line with empty content.
		line.Cortex.Capture = "missing"
		st.MissingCapture++
		return finish(line, meta, st), nil
	}
	body := capture.Forwarded
	if len(body) == 0 {
		body = capture.Original
	}
	// A compressed request body, rare, is decoded first or withheld, as a response's is.
	body, decoded := decodedBody(&model.ResponseCapture{Header: capture.Header, Body: body})
	if !decoded {
		line.Cortex.Capture = "undecodable"
		st.MissingCapture++
		return finish(line, meta, st), nil
	}
	ps.lab.content(body, false, line.labels)
	counts := meta
	reqOut := body
	if !f.Raw {
		out, js := red.JSON(toolNamesIn(body, toolNamesOf(req, resp), red, ps, counts))
		reqOut = out
		addStats(counts, js.Redacted)
		if js.SkippedBinary > 0 {
			counts["skipped_binary"] += js.SkippedBinary
		}
		st.SkippedBinary += js.SkippedBinary
		st.SkippedBinaryBytes += js.SkippedBinaryBytes
		// The ids that link a request to a person or a machine (pseudonym.go).
		if out, n := ps.apply(reqOut, id); n > 0 {
			reqOut = out
			counts["user_id"] += n
		}
		// The person's instruction and memory files, as same-length filler (instructions.go).
		if out, n := fillInstructions(reqOut); n > 0 {
			reqOut = out
			counts["instructions"] += n
		}
		if ps.idn != nil {
			reqOut = ps.idn.applyBody(reqOut, counts)
		}
		// A thinking block any pass changed (a secret, or a home path the identity rules
		// replaced) no longer matches its signature: marked, after every pass.
		if !bytes.Equal(reqOut, body) {
			if changed := changedThinking(body, reqOut); len(changed) > 0 {
				line.Cortex.RedactedThinking = &RedactedThinking{Request: changed}
				st.ThinkingRedacted += len(changed)
			}
		}
	}
	line.Request = jsonValue(reqOut)
	// The response is captured on the response event; an older capture holds it on the request's.
	r := capture.Response
	if resp != nil {
		if rc, ok, err := a.Capture(id, resp.Seq); err == nil && ok && rc != nil && rc.Response != nil {
			r = rc.Response
		}
	}
	if r == nil && resp != nil {
		// The request was captured and its response was not: marked, not left as a silent null.
		line.Cortex.Capture = "missing-response"
		st.MissingCapture++
		return finish(line, counts, st), nil
	}
	if r != nil {
		if r.Status != 0 {
			line.Status = r.Status
		}
		line.Cortex.ResponseTruncated = r.Truncated || r.Incomplete
		// A body stored compressed is decoded first: the rules cannot read compressed bytes, and
		// exporting them unread would be redaction off by accident. One in an encoding this
		// cannot decode is withheld, and the line says so.
		body, ok := decodedBody(r)
		if !ok {
			line.Cortex.Capture = "undecodable"
			st.MissingCapture++
			return finish(line, counts, st), nil
		}
		respOut := body
		thinking := 0 // the response's thinking blocks some pass changed
		// A body that is not JSON goes through the SSE layer, whatever its content type says:
		// a stream with no type, a wrong one, or a leading comment or BOM must still be
		// reassembled, and the SSE layer redacts a body with no data: line as text.
		stream := isEventStream(r) || !json.Valid(body)
		ps.lab.content(body, stream, line.labels)
		if !f.Raw {
			named := toolNamesIn(body, toolNamesOf(req, resp), red, ps, counts) // the tool names, as toolCalls has them
			if stream {
				out, ss := red.SSECut(named, r.Truncated || r.Incomplete)
				respOut = out
				addStats(counts, ss.Redacted)
				thinking = ss.ThinkingRedacted
				if ss.SkippedBinary > 0 {
					counts["skipped_binary"] += ss.SkippedBinary
				}
				st.SkippedBinary += ss.SkippedBinary
				st.SkippedBinaryBytes += ss.SkippedBinaryBytes
			} else {
				out, js := red.JSON(named)
				respOut = out
				addStats(counts, js.Redacted)
				if js.SkippedBinary > 0 {
					counts["skipped_binary"] += js.SkippedBinary
				}
				st.SkippedBinary += js.SkippedBinary
				st.SkippedBinaryBytes += js.SkippedBinaryBytes
			}
			if ps.idn != nil {
				respOut = ps.idn.applyBody(respOut, counts)
			}
			// A thinking block any pass changed is marked, after every pass (C17a): in a
			// non-streamed response by its content, in a stream by its deltas.
			if stream {
				thinking = max(thinking, changedStreamThinking(body, respOut))
			} else {
				thinking = changedResponseThinking(body, respOut)
			}
			if thinking > 0 {
				if line.Cortex.RedactedThinking == nil {
					line.Cortex.RedactedThinking = &RedactedThinking{}
				}
				line.Cortex.RedactedThinking.Response = thinking
				st.ThinkingRedacted += thinking
			}
		}
		if stream {
			line.Response = stringValue(respOut) // the SSE text exactly as sent (C6)
		} else {
			line.Response = jsonValue(respOut)
		}
	}
	return finish(line, counts, st), nil
}

// finish puts a line's redaction counts on it and into the totals.
func finish(line Line, counts content.Stats, st *Stats) Line {
	if len(counts) > 0 {
		line.Cortex.Redactions = counts
		for k, v := range counts {
			if k != "skipped_binary" {
				st.Redacted[k] += v
			}
		}
	}
	return line
}

// decodedBody returns a response's body as the upstream meant it: decompressed when it was
// stored compressed. ok is false for an encoding this cannot decode, or a body that does not
// decompress: the caller withholds it.
func decodedBody(r *model.ResponseCapture) ([]byte, bool) {
	// Every Content-Encoding value, not only the first: "identity" then "gzip" is gzip. More
	// than one real coding is withheld rather than undone in order.
	var codings []string
	for _, v := range r.Header.Values("Content-Encoding") {
		for _, c := range strings.Split(v, ",") {
			if c = strings.ToLower(strings.TrimSpace(c)); c != "" && c != "identity" {
				codings = append(codings, c)
			}
		}
	}
	if r.Decoded || len(codings) == 0 {
		return r.Body, true
	}
	if len(codings) > 1 {
		return nil, false
	}
	enc := codings[0]
	var rd io.ReadCloser
	var err error
	switch enc {
	case "gzip", "x-gzip":
		rd, err = gzip.NewReader(bytes.NewReader(r.Body))
	case "deflate":
		rd, err = zlib.NewReader(bytes.NewReader(r.Body))
	case "zstd":
		var d *zstd.Decoder
		if d, err = zstd.NewReader(bytes.NewReader(r.Body)); err == nil {
			rd = d.IOReadCloser()
		}
	default:
		return nil, false
	}
	if err != nil {
		return nil, false
	}
	defer rd.Close()
	out, err := io.ReadAll(io.LimitReader(rd, maxDecodedBody+1))
	if err != nil && !r.Truncated || len(out) > maxDecodedBody {
		return nil, false
	}
	return out, true
}

// maxDecodedBody bounds a decompressed response: a small body that inflates without limit is
// withheld rather than read whole. A few times the capture's own bound, so a real response
// fits and a decompression bomb costs little memory.
const maxDecodedBody = 64 << 20

func addStats(to, from content.Stats) {
	for k, v := range from {
		to[k] += v
	}
}

// isEventStream reports whether a response is an SSE stream: by its content type, or by its
// first bytes when the type is missing.
func isEventStream(r *model.ResponseCapture) bool {
	return strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "event-stream")
}

// changedStreamThinking counts the thinking blocks of a stream whose deltas the redaction
// changed: the content blocks (by index) with a thinking_delta line that differs. Every pass keeps
// the stream's lines, one for one; where the counts differ it cannot tell, and returns 0.
func changedStreamThinking(before, after []byte) int {
	if bytes.Equal(before, after) {
		return 0
	}
	bl, al := bytes.Split(before, []byte("\n")), bytes.Split(after, []byte("\n"))
	if len(bl) != len(al) {
		return 0
	}
	blocks := map[int]bool{}
	for i := range bl {
		if bytes.Equal(bl[i], al[i]) || !bytes.Contains(bl[i], []byte(`"thinking_delta"`)) {
			continue
		}
		data, ok := bytes.CutPrefix(bytes.TrimRight(bl[i], "\r"), []byte("data:"))
		if !ok {
			continue
		}
		var ev struct {
			Index int `json:"index"`
		}
		if json.Unmarshal(bytes.TrimSpace(data), &ev) == nil {
			blocks[ev.Index] = true
		}
	}
	return len(blocks)
}

// changedResponseThinking counts the thinking blocks of a JSON response's content whose text the
// redaction changed.
func changedResponseThinking(before, after []byte) int {
	type block struct {
		Type     string `json:"type"`
		Thinking string `json:"thinking"`
	}
	var b, a struct {
		Content []block `json:"content"`
	}
	if json.Unmarshal(before, &b) != nil || json.Unmarshal(after, &a) != nil || len(a.Content) != len(b.Content) {
		return 0
	}
	n := 0
	for j := range b.Content {
		if b.Content[j].Type == "thinking" && b.Content[j].Thinking != a.Content[j].Thinking {
			n++
		}
	}
	return n
}

// jsonValue is b as a JSON value: itself when it is valid JSON, else as a JSON string.
func jsonValue(b []byte) json.RawMessage {
	if len(bytes.TrimSpace(b)) == 0 {
		return json.RawMessage(`null`)
	}
	if json.Valid(b) {
		return json.RawMessage(b)
	}
	return stringValue(b)
}

// stringValue is b as a JSON string.
func stringValue(b []byte) json.RawMessage {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(string(b))
	return json.RawMessage(bytes.TrimRight(buf.Bytes(), "\n"))
}

// changedThinking returns the positions of the thinking blocks in a request's messages whose
// text the redaction changed ("messages.3.content.0"): prior turns sent back to the model.
func changedThinking(before, after []byte) []string {
	type block struct {
		Type     string `json:"type"`
		Thinking string `json:"thinking"`
	}
	type msg struct {
		Content json.RawMessage `json:"content"`
	}
	var b, a struct {
		Messages []msg `json:"messages"`
	}
	if json.Unmarshal(before, &b) != nil || json.Unmarshal(after, &a) != nil || len(a.Messages) != len(b.Messages) {
		return nil
	}
	var out []string
	for i := range b.Messages {
		var bb, ab []block
		if json.Unmarshal(b.Messages[i].Content, &bb) != nil || json.Unmarshal(a.Messages[i].Content, &ab) != nil || len(bb) != len(ab) {
			continue
		}
		for j := range bb {
			if bb[j].Type == "thinking" && bb[j].Thinking != ab[j].Thinking {
				out = append(out, "messages."+strconv.Itoa(i)+".content."+strconv.Itoa(j))
			}
		}
	}
	return out
}
