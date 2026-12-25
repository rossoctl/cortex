// Package contentexport writes a session's model calls WITH THEIR CONTENT, as Inference-Perf wire
// JSONL (#1925): one line per model call, its forwarded request and its response as the upstream
// sent them, redacted by default (#1921).
//
// IT IS NOT THE CONTENT-FREE EXPORT. core/sessionexport and GET /v1/export carry no content by
// construction, so their output can leave the machine; nothing here is reachable from them, and
// nothing there gains a content field (#1925 C4). This package has its own command and its own
// loopback-only route, as decided on #1925.
//
// REDACTION IS THE DEFAULT. Every content field goes through core/redact/content: the request
// and a JSON response by its JSON layer, a streamed response by its SSE layer, which reassembles
// a secret split across deltas and keeps the stream's events and framing. Filter.Raw turns it
// off; the callers make that an explicit choice with a warning (C18).
//
// THE OPT-OUT HOLDS. A session that asked not to be recorded (#1923) has nothing archived after
// its opt-out, so nothing after it can be exported; what was archived before it exports as usual
// (C20). A session that is only a marker exports no lines, and Stats says so.
package contentexport

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/redact/content"
	"github.com/rossoctl/cortex/core/session"
	"github.com/rossoctl/cortex/core/session/archive"
	"github.com/rossoctl/cortex/core/session/timeline"
	"github.com/rossoctl/cortex/core/session/toolpair"
	"github.com/rossoctl/cortex/core/sessionexport"
)

// Filter selects what Write exports.
type Filter struct {
	// Sessions are the ids to export: required in version 1 (C1). An id the archive does not hold
	// is an error naming the ones it does, before anything is written.
	Sessions []string
	// Since is the oldest model call to export; the zero time exports every one.
	Since time.Time
	// Raw exports the content unredacted (C18). The callers allow it only on the loopback route,
	// only when asked, and with a warning.
	Raw bool
	// Identity tunes identity redaction (identity.go); the zero value is the default. A raw
	// export does none.
	Identity IdentityConfig
	// Labels adds entries to the label lists (labels.go), which are read from Identity.ListDir.
	// A raw export is labelled too.
	Labels LabelConfig
	// RequestBody is which request body each line carries (requestbody.go): "" is
	// RequestForwarded, the export as it was before the choice existed. Scan labels the same
	// bodies Write would write.
	RequestBody RequestBody
}

// Stats is what Write exported.
type Stats struct {
	// Lines is how many wire lines were written; Sessions how many sessions gave at least one.
	Lines, Sessions int
	// Withheld lists the requested sessions that are only an opt-out marker: nothing to export.
	Withheld []string
	// MissingCapture counts the lines whose call the archive holds without its capture (C24).
	MissingCapture int
	// Redacted counts the redactions by category, over every line; SkippedBinary the images,
	// audio and documents skipped unread; ThinkingRedacted the thinking blocks changed, whose
	// signatures no longer match (C17a).
	Redacted                          content.Stats
	SkippedBinary, SkippedBinaryBytes int
	ThinkingRedacted                  int
	// Truncated lists the sessions longer than maxEvents: their oldest calls are not exported.
	Truncated []string
	// Labels counts the labelled lines by label (labels.go); LabelledSessions gives each labelled
	// session's labels, sorted. MarkerCheck and ClientCheck are false when no marking, or no
	// client, is listed.
	Labels                   map[string]int
	LabelledSessions         map[string][]string
	MarkerCheck, ClientCheck bool
}

// UnknownSessionsError names the requested ids the archive does not hold, and the ones it does.
type UnknownSessionsError struct{ Requested, Known []string }

// Error is bounded as the content-free export's is, and by its code: the session API sends it as
// a 400 and agentop reads 512 bytes of one, so an archive of many sessions must not push the
// message past what the client reads (it then shows no ids at all; from the hostile review).
func (e *UnknownSessionsError) Error() string {
	msg := (&sessionexport.UnknownSessionsError{Requested: e.Requested, Known: e.Known}).Error()
	return "contentexport" + strings.TrimPrefix(msg, "sessionexport") // the same length: the budget holds
}

// ErrNoSessions is Write's answer to a Filter that names no session: version 1 exports named
// sessions only.
var ErrNoSessions = errors.New("contentexport: name at least one session")

// maxEvents bounds the events of one session held at once (C29, bounded memory): the pairing
// needs a session's events together. The newest are kept, as the content-free export does, and
// the lines of a longer session are labelled truncated. A variable only so a test can lower it.
var maxEvents = 200_000

// Write exports the named sessions' model calls to w, one wire line each, in order of time then
// seq (C23), redacted unless f.Raw. It returns what it wrote. An error before the first line
// (no session named, an unknown one) leaves w untouched; a read error past it leaves every
// complete line written valid.
func Write(a *archive.Archive, w io.Writer, f Filter) (Stats, error) {
	st := Stats{Redacted: content.Stats{}}
	if len(f.Sessions) == 0 {
		return st, ErrNoSessions
	}
	summaries := map[string]session.SessionSummary{}
	for _, s := range a.Summaries() {
		summaries[s.ID] = s
	}
	var missing []string
	for _, id := range f.Sessions {
		if _, ok := summaries[id]; !ok {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		known := slices.Sorted(maps.Keys(summaries))
		slices.Sort(missing)
		return st, &UnknownSessionsError{Requested: missing, Known: known}
	}
	lab, err := newLabeler(listDir(f.Identity), f.Labels)
	if err != nil {
		return st, err // a list that cannot be read: refused, not exported unlabelled
	}
	st.MarkerCheck, st.ClientCheck = lab.markers != nil, lab.clients != nil
	red, ps := content.New(), newPseudonyms() // one pseudonym key per export run
	ps.lab = lab
	if !f.Raw {
		idn, err := newIdentity(ps, f.Identity)
		if err != nil {
			return st, err // a list that cannot be read: refused, not exported unredacted
		}
		ps.idn = idn
	}
	bw := bufio.NewWriter(w)
	for _, id := range f.Sessions {
		n, err := writeSession(a, bw, id, f, red, ps, &st)
		if err != nil {
			_ = bw.Flush()
			return st, err
		}
		if n > 0 {
			st.Sessions++
		} else if summaries[id].NoRecord {
			st.Withheld = append(st.Withheld, id)
		}
	}
	return st, bw.Flush()
}

// writeSession writes one session's lines and returns how many.
func writeSession(a *archive.Archive, w *bufio.Writer, id string, f Filter, red *content.Redactor, ps *pseudonyms, st *Stats) (int, error) {
	events, truncated, err := a.Newest(context.Background(), id, f.Since, maxEvents)
	if err != nil {
		return 0, err
	}
	if truncated {
		st.Truncated = append(st.Truncated, id)
	}
	// Each call's prompt, from the timeline, which wants the events in seq order: before the
	// sort by time below.
	prompts := map[uint64]int{} // by request seq
	var last time.Time
	if len(events) > 0 {
		last = events[len(events)-1].At
	}
	for _, tu := range timeline.Build(id, events, last).Turns {
		if tu.Prompt > 0 {
			prompts[tu.Seq] = tu.Prompt
		}
	}
	slices.SortStableFunc(events, func(x, y model.SessionEvent) int {
		if c := x.At.Compare(y.At); c != 0 {
			return c
		}
		return int(x.Seq) - int(y.Seq)
	})
	paired := toolpair.Calls(events, toolpair.Options{Arguments: true})
	asked := map[uint64][]ToolCall{} // by the seq of the response that asked for them
	for _, c := range paired.Calls {
		tc := ToolCall{CallIndex: c.CallIndex, Tool: c.Name, StartedAt: c.Start.UTC(), EndReason: string(c.EndReason), IsError: c.IsError}
		if c.End != nil {
			tc.DurationMs = c.End.Sub(c.Start).Milliseconds()
		}
		asked[c.CallSeq] = append(asked[c.CallSeq], tc)
	}
	responses := responsesByRequest(events, paired.Turns)
	capture := sessionCaptures(a, id, captureSeqs(events, responses))
	n := 0
	sessionLabels := map[string]bool{}
	defer func() {
		if len(sessionLabels) > 0 {
			if st.LabelledSessions == nil {
				st.LabelledSessions = map[string][]string{}
			}
			st.LabelledSessions[id] = sortedLabels(sessionLabels)
		}
	}()
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for i := range events {
		req := &events[i]
		if req.Inference == nil || req.Phase != model.SessionRequest {
			continue // a model call is one line: its request, with its response (C5)
		}
		line, err := buildLine(capture, id, req, responses[req.Seq], asked, f, red, ps, st)
		if err != nil {
			return n, err
		}
		line.Cortex.Prompt = prompts[req.Seq]
		if truncated {
			// The session's oldest calls are not in the export (maxEvents): said on every line.
			line.labels[LabelTruncated] = true
		}
		line.Cortex.Labels = sortedLabels(line.labels)
		for _, l := range line.Cortex.Labels {
			if st.Labels == nil {
				st.Labels = map[string]int{}
			}
			st.Labels[l]++
			sessionLabels[l] = true
		}
		if err := enc.Encode(line); err != nil {
			return n, err
		}
		n++
		st.Lines++
	}
	return n, nil
}

// captureFunc reads the capture of one of a session's events, as archive.Archive.Capture does.
type captureFunc func(seq uint64) (*model.RequestCapture, bool, error)

// sessionCaptures is how an export reads a session's captures: an archive.Captures planned with
// every event the export reads one of, so each segment is read once for all of them, where
// Capture reads it twice for each. A var so a test can see the reads go through it.
var sessionCaptures = func(a *archive.Archive, id string, seqs []uint64) captureFunc {
	return a.Captures(id, seqs).Capture
}

// captureSeqs is the events an export of events reads the captures of: each model call's request,
// and its response.
func captureSeqs(events []model.SessionEvent, responses map[uint64]*model.SessionEvent) []uint64 {
	var seqs []uint64
	for i := range events {
		req := &events[i]
		if req.Inference == nil || req.Phase != model.SessionRequest {
			continue
		}
		seqs = append(seqs, req.Seq)
		if resp := responses[req.Seq]; resp != nil {
			seqs = append(seqs, resp.Seq)
		}
	}
	return seqs
}

// responsesByRequest maps each model call's request seq to its response row.
//
// THE SAME PAIRING AS THE TOOL CALLS. A call's tool calls are keyed by the seq of the response
// toolpair paired with its request, and the content-free export names them by that seq; a
// second pairing here could pick another response for a reused request id or a request with
// two response rows, and the line would then lose its calls or name the wrong response. So a
// request toolpair paired takes toolpair's response (a denied one counts as none: it is not a
// response record). A request toolpair skips (a side call, an inbound one) is paired by the
// same rule: a response goes to the latest request with its id and direction, and the first
// response wins.
//
// A REQUEST WITH NO ID HAS NO RESPONSE, as before this pairing: rows recorded before request
// ids, and some imports, have none, and toolpair would pair them by position, giving one
// call's response to another. Its line has no responseSeq and no tool calls.
//
// Known limit, never seen live (ids are unique per process): an accepted request and a side
// call that share an id, answered in reverse order, each get the other's response.
func responsesByRequest(events []model.SessionEvent, turns []toolpair.Turn) map[uint64]*model.SessionEvent {
	out := map[uint64]*model.SessionEvent{}
	resolved := map[uint64]bool{} // the requests toolpair paired, by seq
	taken := map[uint64]bool{}    // the response rows toolpair gave a request, by seq
	for _, t := range turns {
		resolved[t.Req.Seq] = true
		if t.Req.RequestID != "" && t.Resp != nil && t.Resp.Phase == model.SessionResponse {
			out[t.Req.Seq] = t.Resp
			taken[t.Resp.Seq] = true
		}
	}
	type key struct {
		id  string
		dir model.Direction
	}
	latest := map[key]*model.SessionEvent{} // the latest request with each id and direction
	for i := range events {
		e := &events[i]
		k := key{e.RequestID, e.Direction}
		switch {
		case e.RequestID == "":
		case e.Phase == model.SessionRequest:
			latest[k] = e
		case e.Phase == model.SessionResponse && !taken[e.Seq]:
			if r := latest[k]; r != nil && !resolved[r.Seq] && out[r.Seq] == nil {
				out[r.Seq] = e
			}
		}
	}
	return out
}
