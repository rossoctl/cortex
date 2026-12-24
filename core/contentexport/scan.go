package contentexport

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/session/archive"
	"github.com/rossoctl/cortex/core/session/toolpair"
	"github.com/rossoctl/cortex/core/sessionexport"
)

// SessionLabels is what Scan found in one session: its model calls, and the labels any of them
// earned, sorted.
type SessionLabels struct {
	Calls  int      `json:"calls"`
	Labels []string `json:"labels,omitempty"`
}

// ScanResult is Scan's answer: each session's calls and labels, and which checks were on.
type ScanResult struct {
	MarkerCheck bool                     `json:"markerCheck"`
	ClientCheck bool                     `json:"clientCheck"`
	Sessions    map[string]SessionLabels `json:"sessions"`
	// RequestBody is the request-body choice the labels were read under, so a client can tell
	// this Cortex honoured it: one from before the choice existed leaves it out.
	RequestBody RequestBody `json:"requestBody,omitempty"`
}

// Scan runs the content label checks of an export (labels.go) over sessions, writing no content:
// for choosing what to export before exporting it. f.Sessions names the sessions, every one the
// archive holds when empty; an id the archive does not hold is an UnknownSessionsError. Since,
// Labels and Identity.ListDir apply as in Write. A session's labels are those Write would give
// its lines, joined.
//
// ctx ends the scan, within a session too: a client that gave up does not keep the archive being
// read.
func Scan(ctx context.Context, a *archive.Archive, f Filter) (ScanResult, error) {
	res := ScanResult{Sessions: map[string]SessionLabels{}, RequestBody: f.choice()}
	known := map[string]bool{}
	var all []string
	for _, s := range a.Summaries() {
		known[s.ID] = true
		all = append(all, s.ID)
	}
	ids := f.Sessions
	if len(ids) == 0 {
		ids = all
	}
	var missing []string
	for _, id := range ids {
		if !known[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		slices.Sort(all)
		return res, &UnknownSessionsError{Requested: missing, Known: all}
	}
	lab, err := newLabeler(listDir(f.Identity), f.Labels)
	if err != nil {
		return res, err
	}
	res.MarkerCheck, res.ClientCheck = lab.markers != nil, lab.clients != nil
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		sl, err := scanSession(ctx, a, id, f, lab, func(id string, seqs []uint64) captureFunc {
			return sessionCaptures(a, id, seqs)
		})
		if err != nil {
			return res, err
		}
		res.Sessions[id] = sl
	}
	return res, nil
}

// scanSession labels one session's model calls as buildLine does, without building lines. It
// stops with ctx's error when ctx ends: while reading the events, before each capture read, and
// before it returns. It reads the captures with what open returns, planned with every event it
// may read the capture of (sessionCaptures; a test counts the reads).
func scanSession(ctx context.Context, a *archive.Archive, id string, f Filter, lab *labeler,
	open func(id string, seqs []uint64) captureFunc) (SessionLabels, error) {
	events, truncated, err := a.Newest(ctx, id, f.Since, maxEvents)
	if err != nil {
		return SessionLabels{}, err
	}
	if err := ctx.Err(); err != nil {
		return SessionLabels{}, err
	}
	slices.SortStableFunc(events, func(x, y model.SessionEvent) int {
		if c := x.At.Compare(y.At); c != 0 {
			return c
		}
		return int(x.Seq) - int(y.Seq)
	})
	responses := responsesByRequest(events, toolpair.Calls(events, toolpair.Options{}).Turns)
	var capture captureFunc
	if lab.markers != nil || lab.clients != nil {
		capture = open(id, captureSeqs(events, responses))
	}
	labels := map[string]bool{}
	var out SessionLabels
	for i := range events {
		req := &events[i]
		if req.Inference == nil || req.Phase != model.SessionRequest {
			continue
		}
		out.Calls++
		if req.Imported() {
			labels[LabelImported] = true
		}
		if truncated {
			labels[LabelTruncated] = true
		}
		if lab.markers == nil && lab.clients == nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return SessionLabels{}, err
		}
		if !req.Imported() {
			// The recorded host, as Write labels it: before the content, which may be missing.
			lab.host(sessionexport.FromEvent(req, id).Host, labels)
		}
		rq, ok, err := capture(req.Seq)
		if err != nil || !ok || rq == nil {
			continue // no content to check: Write marks such a line missing
		}
		// The request bodies Write would write under the same choice (requestBodies), each
		// checked: a label found only in the client's body is still the line's label.
		choice := f.choice()
		body, origBody, _, missingOriginal := requestBodies(rq, choice)
		if choice == RequestOriginal && missingOriginal {
			continue // Write withholds such a call whole ("missing-original"), its response too
		}
		b, decoded := decodedBody(&model.ResponseCapture{Header: rq.Header, Body: body})
		var ob []byte
		if decoded && origBody != nil {
			ob, decoded = decodedBody(&model.ResponseCapture{Header: rq.Header, Body: origBody})
		}
		if !decoded {
			continue // Write withholds such a call whole ("undecodable"), its response too
		}
		lab.content(b, false, labels)
		if ob != nil {
			lab.content(ob, false, labels)
		}
		if err := ctx.Err(); err != nil {
			return SessionLabels{}, err // before the response's capture, read apart
		}
		r := rq.Response
		if resp := responses[req.Seq]; resp != nil {
			if rc, ok, err := capture(resp.Seq); err == nil && ok && rc != nil && rc.Response != nil {
				r = rc.Response
			}
		}
		if r != nil {
			if b, decoded := decodedBody(r); decoded {
				lab.content(b, isEventStream(r) || !json.Valid(b), labels)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return SessionLabels{}, err // a scan cut short after its last capture read is not a whole one
	}
	out.Labels = sortedLabels(labels)
	return out, nil
}
