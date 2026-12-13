package contentexport

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
)

// Scan gives each session the calls and labels the export would give its lines, writing no
// content: every session when none is named, and an unknown one is an error.
func TestScan_MatchesTheExportsLabels(t *testing.T) {
	dir := writeLists(t, map[string]string{
		markersFile: "Example Confidential\n",
		clientsFile: "Globex Holdings\n",
	})
	a := withArchive(t, func(s *session.Store) {
		callAt(s, sessA, "a1", "gw.example.net", `{"messages":[]}`, `{"content":[]}`)
		callAt(s, sessA, "a2", "gw.example.net", `{"messages":[]}`, splitStreamOf("Example Con", "fidential"))
		callAt(s, sessB, "b1", "gw.example.net", `{"messages":[{"role":"user","content":"globex holdings"}]}`, `{}`)
		callAt(s, sessC, "c1", "elsewhere.example", `{}`, `{}`)
	})
	cfg := testConfig(t)
	cfg.ListDir = dir
	res, err := Scan(context.Background(), a, Filter{Identity: cfg})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]SessionLabels{
		sessA: {Calls: 2, Labels: []string{LabelMarker}},
		sessB: {Calls: 1, Labels: []string{LabelClient}},
		sessC: {Calls: 1}, // the scan checks no gateway: elsewhere.example is no label
	}
	if !res.MarkerCheck || !res.ClientCheck || len(res.Sessions) != 3 {
		t.Fatalf("scan %+v", res)
	}
	for id, w := range want {
		if g := res.Sessions[id]; g.Calls != w.Calls || !slices.Equal(g.Labels, w.Labels) {
			t.Errorf("%s: %+v, want %+v", id, g, w)
		}
	}
	// The export of the same sessions labels them the same way.
	var out bytes.Buffer
	st, err := Write(a, &out, Filter{Sessions: []string{sessA, sessB, sessC}, Identity: cfg})
	if err != nil {
		t.Fatal(err)
	}
	for id, w := range want {
		if !slices.Equal(st.LabelledSessions[id], w.Labels) {
			t.Errorf("export %s: %v, scan %v", id, st.LabelledSessions[id], w.Labels)
		}
	}
	one, err := Scan(context.Background(), a, Filter{Sessions: []string{sessB}, Identity: cfg})
	if err != nil || len(one.Sessions) != 1 {
		t.Errorf("one session: %+v %v", one, err)
	}
	var unknown *UnknownSessionsError
	if _, err := Scan(context.Background(), a, Filter{Sessions: []string{"nope"}, Identity: cfg}); !errors.As(err, &unknown) {
		t.Errorf("unknown session: %v", err)
	}
	// Since applies as in the export: a session with no call since then has none, and no label.
	late, err := Scan(context.Background(), a, Filter{Since: time.Now().Add(time.Hour), Identity: cfg})
	if err != nil || late.Sessions[sessA].Calls != 0 || late.Sessions[sessA].Labels != nil {
		t.Errorf("since: %+v %v", late.Sessions[sessA], err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Scan(ctx, a, Filter{Identity: cfg}); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled scan: %v", err)
	}
}

// endsAfter is a context whose Err is nil for its first n calls and Canceled after: a client
// that goes away while a session is being scanned.
type endsAfter struct {
	context.Context
	n int
}

func (c *endsAfter) Err() error {
	if c.n--; c.n < 0 {
		return context.Canceled
	}
	return nil
}

// A client that goes away during a session's scan ends it there, not at the next session: with
// one large session, the scan would otherwise read it to its end (from the review of #2402).
func TestScan_EndsWithinASession(t *testing.T) {
	dir := writeLists(t, map[string]string{markersFile: "Example Confidential\n"})
	a := withArchive(t, func(s *session.Store) {
		callAt(s, sessA, "a1", "gw.example.net", `{"messages":[]}`, `{"content":[]}`)
		callAt(s, sessA, "a2", "gw.example.net", `{"messages":[]}`, `{"content":[]}`)
	})
	cfg := testConfig(t)
	cfg.ListDir = dir
	// Scan checks ctx once before the session; it ends on the next check, inside the session.
	ctx := &endsAfter{Context: context.Background(), n: 1}
	if _, err := Scan(ctx, a, Filter{Sessions: []string{sessA}, Identity: cfg}); !errors.Is(err, context.Canceled) {
		t.Errorf("a scan whose client went away mid-session: %v", err)
	}
}

// A client that goes away while a call's captures are read ends the scan there: after the
// request's capture, the response's (read apart) is not read, and after the last capture the scan
// does not return as whole (from the review of #2402). The reader ends the client at its k-th read.
func TestScan_EndsAfterACaptureRead(t *testing.T) {
	dir := writeLists(t, map[string]string{markersFile: "Example Confidential\n"})
	a := withArchive(t, func(s *session.Store) {
		callAt(s, sessA, "a1", "gw.example.net", `{"messages":[]}`, `{"content":[]}`)
	})
	cfg := testConfig(t)
	cfg.ListDir = dir
	f := Filter{Sessions: []string{sessA}, Identity: cfg}
	lab, err := newLabeler(listDir(f.Identity), f.Labels)
	if err != nil {
		t.Fatal(err)
	}
	for k := 0; k <= 2; k++ {
		ctx, cancel := context.WithCancel(context.Background())
		reads := 0
		read := func(id string, seqs []uint64) captureFunc {
			c := a.Captures(id, seqs)
			return func(seq uint64) (*model.RequestCapture, bool, error) {
				if reads++; reads == k {
					cancel()
				}
				return c.Capture(seq)
			}
		}
		_, err := scanSession(ctx, a, sessA, f, lab, read)
		cancel()
		switch {
		case k == 0 && (err != nil || reads != 2):
			t.Fatalf("a scan not ended: %v after %d reads (want the request's and the response's)", err, reads)
		case k > 0 && (!errors.Is(err, context.Canceled) || reads != k):
			t.Errorf("ended at read %d: %v after %d reads", k, err, reads)
		}
	}
}

// A request body that cannot be decoded is withheld whole by the export, its response too, so
// the scan does not label the call from its response either (from the hostile review).
func TestScan_UndecodableRequestIsNotLabelled(t *testing.T) {
	dir := writeLists(t, map[string]string{markersFile: "Example Confidential\n"})
	a := withArchive(t, func(s *session.Store) {
		inf := &pipeline.InferenceExtension{Model: "claude-x"}
		s.AppendCapture(sessA, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest, RequestID: "r1",
			HTTPPath: "/v1/messages", Inference: inf},
			&pipeline.RequestCapture{Header: http.Header{"Content-Encoding": {"identity, gzip, br"}}, Forwarded: []byte("not gzip")})
		s.AppendCapture(sessA, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionResponse, RequestID: "r1", Inference: inf},
			&pipeline.RequestCapture{Response: &pipeline.ResponseCapture{Status: 200, Body: []byte(`{"text":"Example Confidential"}`)}})
	})
	cfg := testConfig(t)
	cfg.ListDir = dir
	res, err := Scan(context.Background(), a, Filter{Identity: cfg})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	st, err := Write(a, &out, Filter{Sessions: []string{sessA}, Identity: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if res.Sessions[sessA].Labels != nil || st.LabelledSessions[sessA] != nil || !strings.Contains(out.String(), `"undecodable"`) {
		t.Errorf("scan %+v, export %v: %s", res.Sessions[sessA], st.LabelledSessions, out.String())
	}
}
