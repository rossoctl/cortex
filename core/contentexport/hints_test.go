package contentexport

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
)

// importedCall appends one model call that an import wrote (a transcript read from disk), as
// call does for a live one.
func importedCall(store *session.Store, id, reqID, reqBody string) {
	inf := &pipeline.InferenceExtension{Model: "claude-x"}
	src := model.ImportedSource("claude-code")
	store.AppendCapture(id, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest, RequestID: reqID,
		HTTPPath: "/v1/messages", Inference: inf, Source: src}, &pipeline.RequestCapture{Forwarded: []byte(reqBody)})
	store.AppendCapture(id, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionResponse, RequestID: reqID,
		Inference: inf, Source: src}, &pipeline.RequestCapture{Response: &pipeline.ResponseCapture{Status: 200, Body: []byte(`{"content":[]}`)}})
}

// linesLabels reads an export's lines and returns each line's cortex.labels, in order.
func linesLabels(t *testing.T, export []byte) [][]string {
	t.Helper()
	var out [][]string
	sc := bufio.NewScanner(bytes.NewReader(export))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var l Line
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			t.Fatal(err)
		}
		out = append(out, l.Cortex.Labels)
	}
	return out
}

// Nothing is left out for being imported: an imported call is exported, labelled imported, and a
// live call beside it is not.
func TestWrite_ImportedCallsAreLabelledNotLeftOut(t *testing.T) {
	a := withArchive(t, func(s *session.Store) {
		importedCall(s, sessA, "i1", `{"messages":[{"role":"user","content":"imported"}]}`)
		call(s, sessA, "r1", `{"messages":[{"role":"user","content":"live"}]}`, `{"content":[]}`)
	})
	var out bytes.Buffer
	st, err := Write(a, &out, Filter{Sessions: []string{sessA}, Identity: testConfig(t)})
	if err != nil {
		t.Fatal(err)
	}
	got := linesLabels(t, out.Bytes())
	if st.Lines != 2 || len(got) != 2 || !slices.Contains(got[0], LabelImported) || slices.Contains(got[1], LabelImported) {
		t.Errorf("%d lines, labels %v: want both lines, the first labelled imported", st.Lines, got)
	}
}

// A session longer than the export reads keeps its newest calls, is listed in Stats.Truncated,
// and every exported line of it is labelled truncated; a session that fits is not.
func TestWrite_ALongSessionIsLabelledTruncated(t *testing.T) {
	old := maxEvents
	maxEvents = 4 // two calls: a request and a response each
	t.Cleanup(func() { maxEvents = old })
	a := withArchive(t, func(s *session.Store) {
		for _, id := range []string{"r1", "r2", "r3"} {
			call(s, sessA, id, `{"messages":[]}`, `{"content":[]}`)
		}
		call(s, sessB, "b1", `{"messages":[]}`, `{"content":[]}`)
	})
	var out bytes.Buffer
	st, err := Write(a, &out, Filter{Sessions: []string{sessA, sessB}, Identity: testConfig(t)})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(st.Truncated, []string{sessA}) {
		t.Errorf("truncated = %v, want [%s]", st.Truncated, sessA)
	}
	got := linesLabels(t, out.Bytes())
	if len(got) != 3 {
		t.Fatalf("%d lines, want 2 of A and 1 of B: %v", len(got), got)
	}
	for i, ls := range got {
		if want := i < 2; slices.Contains(ls, LabelTruncated) != want {
			t.Errorf("line %d labels %v: truncated should be %v", i, ls, want)
		}
	}
}

// Scan gives a session the labels Write gives its lines, imported and truncated included, so the
// picker and --list show them.
func TestScan_ImportedAndTruncatedLabels(t *testing.T) {
	old := maxEvents
	maxEvents = 4
	t.Cleanup(func() { maxEvents = old })
	a := withArchive(t, func(s *session.Store) {
		importedCall(s, sessA, "i1", `{"messages":[]}`)
		for _, id := range []string{"r1", "r2", "r3"} {
			call(s, sessB, id, `{"messages":[]}`, `{"content":[]}`)
		}
		call(s, sessC, "c1", `{"messages":[]}`, `{"content":[]}`)
	})
	res, err := Scan(context.Background(), a, Filter{Sessions: []string{sessA, sessB, sessC}, Identity: testConfig(t)})
	if err != nil {
		t.Fatal(err)
	}
	if ls := res.Sessions[sessA].Labels; !slices.Contains(ls, LabelImported) {
		t.Errorf("A %v: want imported", ls)
	}
	if ls := res.Sessions[sessB].Labels; !slices.Contains(ls, LabelTruncated) {
		t.Errorf("B %v: want truncated", ls)
	}
	if ls := res.Sessions[sessC].Labels; slices.Contains(ls, LabelImported) || slices.Contains(ls, LabelTruncated) {
		t.Errorf("C %v: want neither", ls)
	}
}
