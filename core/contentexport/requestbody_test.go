package contentexport

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
	"github.com/rossoctl/cortex/core/session/archive"
)

// rewrittenCall appends one model call whose request a plugin rewrote: the client sent orig,
// Cortex forwarded fwd, and the request event carries the framework's body-mutation record
// naming writers (none when writers is nil).
func rewrittenCall(store *session.Store, id, reqID, orig, fwd string, writers []string) {
	inf := &pipeline.InferenceExtension{Model: "claude-x"}
	ev := pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest, RequestID: reqID,
		HTTPPath: "/v1/messages", Inference: inf}
	if writers != nil {
		rec, _ := json.Marshal(map[string]any{"phase": "request", "plugin": writers[len(writers)-1], "plugins": writers})
		ev.Plugins = map[string]json.RawMessage{"body-mutation": rec}
	}
	var fw []byte
	if fwd != "" {
		fw = []byte(fwd)
	}
	store.AppendCapture(id, ev, &pipeline.RequestCapture{Original: []byte(orig), Forwarded: fw})
	store.AppendCapture(id, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionResponse, RequestID: reqID, Inference: inf},
		&pipeline.RequestCapture{Response: &pipeline.ResponseCapture{Status: 200, Body: []byte(`{"content":[]}`)}})
}

// writeLines runs Write over a with f and returns its lines, decoded, and the raw output.
func writeLines(t *testing.T, a *archive.Archive, f Filter) ([]Line, string) {
	t.Helper()
	var out bytes.Buffer
	if _, err := Write(a, &out, f); err != nil {
		t.Fatal(err)
	}
	return exportLines(t, out.Bytes()), out.String()
}

const (
	origBody = `{"messages":[{"role":"user","content":"the whole question, as typed"}]}`
	fwdBody  = `{"messages":[{"role":"user","content":"the question, compacted"}]}`
)

// The default is the export as it was before the choice: "" and forwarded write the same bytes,
// the forwarded body in request, and none of the new keys. (Every golden file of the package is
// unchanged too.)
func TestWrite_RequestBodyDefaultIsUnchanged(t *testing.T) {
	a := withArchive(t, func(s *session.Store) {
		rewrittenCall(s, sessA, "r1", origBody, fwdBody, []string{"context-guru"})
		rewrittenCall(s, sessA, "r2", origBody, "", nil) // not rewritten
		call(s, sessA, "r3", fwdBody, `{"content":[]}`)  // forwarded only, as a producer may send
	})
	lines, def := writeLines(t, a, Filter{Sessions: []string{sessA}, Identity: testConfig(t)})
	_, fwd := writeLines(t, a, Filter{Sessions: []string{sessA}, Identity: testConfig(t), RequestBody: RequestForwarded})
	if def != fwd {
		t.Fatalf("the default and forwarded differ:\n%s\n%s", def, fwd)
	}
	for _, key := range []string{"originalRequest", "requestRewritten", "missing-original"} {
		if strings.Contains(def, key) {
			t.Errorf("the default writes %q: %s", key, def)
		}
	}
	if len(lines) != 3 || !strings.Contains(string(lines[0].Request), "compacted") ||
		!strings.Contains(string(lines[1].Request), "as typed") || !strings.Contains(string(lines[2].Request), "compacted") {
		t.Errorf("default request bodies: %s", def)
	}
}

// original writes the client's body, and marks a call a plugin rewrote with the plugins' names.
func TestWrite_RequestBodyOriginal(t *testing.T) {
	a := withArchive(t, func(s *session.Store) {
		rewrittenCall(s, sessA, "r1", origBody, fwdBody, []string{"tool-prune", "context-guru"})
		rewrittenCall(s, sessA, "r2", origBody, "", nil)
		rewrittenCall(s, sessA, "r3", origBody, origBody, []string{"context-guru"}) // wrote the same bytes
	})
	lines, out := writeLines(t, a, Filter{Sessions: []string{sessA}, Identity: testConfig(t), RequestBody: RequestOriginal})
	if len(lines) != 3 {
		t.Fatalf("%d lines: %s", len(lines), out)
	}
	for i, l := range lines {
		if !strings.Contains(string(l.Request), "as typed") || l.Cortex.OriginalRequest != nil {
			t.Errorf("line %d: request %s, originalRequest %s", i, l.Request, l.Cortex.OriginalRequest)
		}
	}
	if !lines[0].Cortex.RequestRewritten || strings.Join(lines[0].Cortex.RequestRewrittenBy, ",") != "tool-prune,context-guru" {
		t.Errorf("rewritten call: %+v", lines[0].Cortex)
	}
	for _, i := range []int{1, 2} {
		if lines[i].Cortex.RequestRewritten || lines[i].Cortex.RequestRewrittenBy != nil {
			t.Errorf("line %d is marked rewritten: %+v", i, lines[i].Cortex)
		}
	}
}

// both writes the forwarded body in request and the client's in cortex.originalRequest, only for
// a call whose two bodies differ: one not rewritten writes its body once.
func TestWrite_RequestBodyBoth(t *testing.T) {
	a := withArchive(t, func(s *session.Store) {
		rewrittenCall(s, sessA, "r1", origBody, fwdBody, []string{"context-guru"})
		rewrittenCall(s, sessA, "r2", origBody, "", nil)
	})
	lines, out := writeLines(t, a, Filter{Sessions: []string{sessA}, Identity: testConfig(t), RequestBody: RequestBoth})
	if len(lines) != 2 {
		t.Fatalf("%d lines: %s", len(lines), out)
	}
	if !strings.Contains(string(lines[0].Request), "compacted") || !strings.Contains(string(lines[0].Cortex.OriginalRequest), "as typed") ||
		!lines[0].Cortex.RequestRewritten || strings.Join(lines[0].Cortex.RequestRewrittenBy, ",") != "context-guru" {
		t.Errorf("rewritten call: %s", out)
	}
	if !strings.Contains(string(lines[1].Request), "as typed") || lines[1].Cortex.OriginalRequest != nil || lines[1].Cortex.RequestRewritten {
		t.Errorf("call not rewritten: %s", out)
	}
}

// A secret only in the client's body is redacted in every choice that writes that body, counted,
// and kept only by a raw export. A thinking block a pass changed there is marked as the
// original's. The same home user gets the same marker in both bodies.
func TestWrite_RequestBodyOriginalIsRedacted(t *testing.T) {
	orig := `{"messages":[{"role":"user","content":"use ` + testKey + ` in /Users/nobodyhere/app"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"the key ` + testKey + `","signature":"EqQB"}]}]}`
	fwd := `{"messages":[{"role":"user","content":"[offloaded] /Users/nobodyhere/app"}]}`
	a := withArchive(t, func(s *session.Store) { rewrittenCall(s, sessA, "r1", orig, fwd, []string{"context-guru"}) })
	for _, c := range []RequestBody{RequestOriginal, RequestBoth} {
		lines, out := writeLines(t, a, Filter{Sessions: []string{sessA}, Identity: testConfig(t), RequestBody: c})
		if strings.Contains(out, testKey) || strings.Contains(out, "nobodyhere") {
			t.Errorf("%s: the secret or the user is in the export: %s", c, out)
		}
		if len(lines) != 1 || len(lines[0].Cortex.Redactions) == 0 {
			t.Errorf("%s: no redaction counted: %s", c, out)
		}
		rt := lines[0].Cortex.RedactedThinking
		want := "messages.1.content.0"
		got := ""
		if rt != nil {
			got = strings.Join(rt.Request, ",")
			if c == RequestBoth {
				got = strings.Join(rt.OriginalRequest, ",")
				if len(rt.Request) != 0 {
					t.Errorf("both: the forwarded body's thinking is marked: %+v", rt)
				}
			}
		}
		if got != want {
			t.Errorf("%s: redactedThinking = %+v, want %s", c, rt, want)
		}
		if c == RequestBoth {
			// One pseudonym per export: the home path reads the same in both bodies.
			pr, po := homeMarker(string(lines[0].Request)), homeMarker(string(lines[0].Cortex.OriginalRequest))
			if pr == "" || pr != po {
				t.Errorf("both: the home path reads %q and %q", pr, po)
			}
		}
	}
	_, out := writeLines(t, a, Filter{Sessions: []string{sessA}, Identity: testConfig(t), RequestBody: RequestBoth, Raw: true})
	if !strings.Contains(out, testKey) {
		t.Errorf("raw both: the client's body is not as recorded: %s", out)
	}
}

// homeMarker is what stands for /Users/nobodyhere in s: the text between "/Users/" and "/app".
func homeMarker(s string) string {
	_, after, ok := strings.Cut(s, "/Users/")
	if !ok {
		return ""
	}
	m, _, ok := strings.Cut(after, "/app")
	if !ok {
		return ""
	}
	return m
}

// A capture without the client's body (a producer that sent only the forwarded one): original
// withholds the request, marked missing-original; both writes the forwarded body and says the
// client's is missing in originalRequestCapture.
func TestWrite_RequestBodyMissingOriginal(t *testing.T) {
	a := withArchive(t, func(s *session.Store) { call(s, sessA, "r1", fwdBody, `{"content":[]}`) })
	lines, out := writeLines(t, a, Filter{Sessions: []string{sessA}, Identity: testConfig(t), RequestBody: RequestOriginal})
	if len(lines) != 1 || lines[0].Cortex.Capture != "missing-original" || string(lines[0].Request) != "null" ||
		strings.Contains(out, "compacted") {
		t.Errorf("original: %s", out)
	}
	lines, out = writeLines(t, a, Filter{Sessions: []string{sessA}, Identity: testConfig(t), RequestBody: RequestBoth})
	if len(lines) != 1 || lines[0].Cortex.Capture != "" || lines[0].Cortex.OriginalRequestCapture != "missing" ||
		!strings.Contains(string(lines[0].Request), "compacted") ||
		lines[0].Cortex.OriginalRequest != nil {
		t.Errorf("both: %s", out)
	}
}

// The plugin names come from the configuration: a control character is dropped, a name is cut,
// at most maxWriters are given, a response-phase record names nothing, and a redacted export
// redacts a name as it does the path.
func TestWrite_RequestRewrittenByIsBounded(t *testing.T) {
	many := []string{"a\x1b[31mb", strings.Repeat("n", 300)}
	for len(many) < maxWriters+5 {
		many = append(many, "p")
	}
	a := withArchive(t, func(s *session.Store) {
		rewrittenCall(s, sessA, "r1", origBody, fwdBody, many)
		rewrittenCall(s, sessA, "r2", origBody, fwdBody, []string{"plugin " + testKey})
		inf := &pipeline.InferenceExtension{Model: "claude-x"}
		rec, _ := json.Marshal(map[string]any{"phase": "response", "plugins": []string{"resp-writer"}})
		s.AppendCapture(sessA, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest, RequestID: "r3",
			HTTPPath: "/v1/messages", Inference: inf, Plugins: map[string]json.RawMessage{"body-mutation": rec}},
			&pipeline.RequestCapture{Original: []byte(origBody), Forwarded: []byte(fwdBody)})
	})
	lines, out := writeLines(t, a, Filter{Sessions: []string{sessA}, Identity: testConfig(t), RequestBody: RequestOriginal})
	if len(lines) != 3 {
		t.Fatalf("%d lines: %s", len(lines), out)
	}
	by := lines[0].Cortex.RequestRewrittenBy
	if len(by) != maxWriters || by[0] != "a[31mb" || len(by[1]) != maxWriterName {
		t.Errorf("names: %q", by)
	}
	if strings.Contains(out, testKey) {
		t.Errorf("a key in a plugin's name is in the export: %s", out)
	}
	if !lines[2].Cortex.RequestRewritten || lines[2].Cortex.RequestRewrittenBy != nil {
		t.Errorf("a response-phase record named the request's writers: %+v", lines[2].Cortex)
	}
}

// A label found only in the client's body labels the call under the choices that write that
// body, not under the default, and Scan (--list, --choose) says the same as Write.
func TestScan_RequestBodyLabelsTheBodiesWritten(t *testing.T) {
	orig := `{"messages":[{"role":"user","content":"Example Confidential: the plan"}]}`
	a := withArchive(t, func(s *session.Store) { rewrittenCall(s, sessA, "r1", orig, fwdBody, []string{"context-guru"}) })
	labels := LabelConfig{Markers: []string{"Example Confidential"}}
	for _, c := range []RequestBody{RequestForwarded, RequestOriginal, RequestBoth} {
		f := Filter{Sessions: []string{sessA}, Identity: testConfig(t), Labels: labels, RequestBody: c}
		lines, out := writeLines(t, a, f)
		want := c != RequestForwarded
		got := len(lines) == 1 && strings.Contains(strings.Join(lines[0].Cortex.Labels, ","), LabelMarker)
		if got != want {
			t.Errorf("%s: labels %v, want the marker %v: %s", c, lines[0].Cortex.Labels, want, out)
		}
		res, err := Scan(context.Background(), a, f)
		if err != nil {
			t.Fatal(err)
		}
		scanned := strings.Contains(strings.Join(res.Sessions[sessA].Labels, ","), LabelMarker)
		if scanned != want || res.RequestBody != c {
			t.Errorf("%s: Scan labels %v (choice %q), want the marker %v", c, res.Sessions[sessA].Labels, res.RequestBody, want)
		}
	}
}

// A plugin that rewrote the request to nothing rewrote it: the archive keeps that body empty, not
// nil, so original marks it, and both writes the empty forwarded body (null), not the client's
// in its place (from the review).
func TestWrite_RequestRewrittenToEmpty(t *testing.T) {
	a := withArchive(t, func(s *session.Store) {
		inf := &pipeline.InferenceExtension{Model: "claude-x"}
		rec, _ := json.Marshal(map[string]any{"phase": "request", "plugins": []string{"emptier"}})
		s.AppendCapture(sessA, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest, RequestID: "r1",
			HTTPPath: "/v1/messages", Inference: inf, Plugins: map[string]json.RawMessage{"body-mutation": rec}},
			&pipeline.RequestCapture{Original: []byte(origBody), Forwarded: []byte{}})
		s.AppendCapture(sessA, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionResponse, RequestID: "r1", Inference: inf},
			&pipeline.RequestCapture{Response: &pipeline.ResponseCapture{Status: 200, Body: []byte(`{"content":[]}`)}})
	})
	for _, c := range []RequestBody{RequestOriginal, RequestBoth} {
		lines, out := writeLines(t, a, Filter{Sessions: []string{sessA}, Identity: testConfig(t), RequestBody: c})
		if len(lines) != 1 || !lines[0].Cortex.RequestRewritten || strings.Join(lines[0].Cortex.RequestRewrittenBy, ",") != "emptier" {
			t.Fatalf("%s: not marked rewritten: %s", c, out)
		}
		if c == RequestBoth && (string(lines[0].Request) != "null" || !strings.Contains(string(lines[0].Cortex.OriginalRequest), "as typed")) {
			t.Errorf("both: %s", out)
		}
	}
}

// A plugin's name is redacted whole, then cut: a key across the cut is not left half there, out
// of every rule's reach (from the review). A name past maxWriterRead is dropped.
func TestWrite_RequestRewrittenByRedactedBeforeTheCut(t *testing.T) {
	name := strings.Repeat("p", 72) + " " + testKey
	a := withArchive(t, func(s *session.Store) {
		rewrittenCall(s, sessA, "r1", origBody, fwdBody, []string{name, strings.Repeat("q", maxWriterRead+1), "kept"})
	})
	lines, out := writeLines(t, a, Filter{Sessions: []string{sessA}, Identity: testConfig(t), RequestBody: RequestOriginal})
	if strings.Contains(out, testKey[:16]) {
		t.Errorf("part of the key is in the export: %s", out)
	}
	by := lines[0].Cortex.RequestRewrittenBy
	if len(by) != 2 || len(by[0]) > maxWriterName || by[1] != "kept" {
		t.Errorf("names: %q", by)
	}
}

// With both and a capture that has only the forwarded body and no response: the line is counted
// once, and not called rewritten, since nothing shows what the client sent (from the review).
func TestWrite_RequestBodyMissingOriginalAndResponse(t *testing.T) {
	a := withArchive(t, func(s *session.Store) {
		inf := &pipeline.InferenceExtension{Model: "claude-x"}
		s.AppendCapture(sessA, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest, RequestID: "r1",
			HTTPPath: "/v1/messages", Inference: inf}, &pipeline.RequestCapture{Forwarded: []byte(fwdBody)})
		s.AppendCapture(sessA, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionResponse, RequestID: "r1", Inference: inf}, nil)
	})
	var out bytes.Buffer
	st, err := Write(a, &out, Filter{Sessions: []string{sessA}, Identity: testConfig(t), RequestBody: RequestBoth})
	if err != nil {
		t.Fatal(err)
	}
	lines := exportLines(t, out.Bytes())
	// Both marks are kept: the response's in capture, the client's body's in its own field.
	if st.MissingCapture != 1 || len(lines) != 1 || lines[0].Cortex.RequestRewritten || lines[0].Cortex.Capture != "missing-response" ||
		lines[0].Cortex.OriginalRequestCapture != "missing" {
		t.Errorf("MissingCapture %d: %s", st.MissingCapture, out.String())
	}
}

// A client's body in an encoding not read, beside a readable forwarded one (#2591's review).
// both writes the forwarded body and the response, marks the original undecodable, and counts
// the line once; Scan labels the forwarded body as Write does. original withholds the line as
// undecodable, since its request is the body that cannot be read. The default is as before.
func TestWrite_RequestBodyUndecodableOriginal(t *testing.T) {
	// Both bodies are read with the client's headers (gzip): the forwarded body is valid gzip, the
	// client's is cut short, so only it cannot be read.
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte(`{"messages":[{"role":"user","content":"Example Confidential compacted"}]}`))
	_ = zw.Close()
	a := withArchive(t, func(s *session.Store) {
		inf := &pipeline.InferenceExtension{Model: "claude-x"}
		s.AppendCapture(sessA, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest, RequestID: "r1",
			HTTPPath: "/v1/messages", Inference: inf},
			&pipeline.RequestCapture{Original: gz.Bytes()[:12], Forwarded: gz.Bytes(),
				Header: http.Header{"Content-Encoding": {"gzip"}}})
		s.AppendCapture(sessA, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionResponse, RequestID: "r1", Inference: inf},
			&pipeline.RequestCapture{Response: &pipeline.ResponseCapture{Status: 200, Body: []byte(`{"content":[]}`)}})
	})
	labels := LabelConfig{Markers: []string{"Example Confidential"}}
	f := Filter{Sessions: []string{sessA}, Identity: testConfig(t), Labels: labels, RequestBody: RequestBoth}
	var out bytes.Buffer
	st, err := Write(a, &out, f)
	if err != nil {
		t.Fatal(err)
	}
	lines := exportLines(t, out.Bytes())
	if len(lines) != 1 || !strings.Contains(string(lines[0].Request), "compacted") || lines[0].Cortex.OriginalRequest != nil ||
		lines[0].Cortex.OriginalRequestCapture != "undecodable" || lines[0].Cortex.Capture != "" ||
		string(lines[0].Response) == "null" || st.MissingCapture != 1 || !lines[0].Cortex.RequestRewritten {
		t.Errorf("both: MissingCapture %d: %s", st.MissingCapture, out.String())
	}
	res, err := Scan(context.Background(), a, f)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(res.Sessions[sessA].Labels, ","), LabelMarker) ||
		!strings.Contains(strings.Join(lines[0].Cortex.Labels, ","), LabelMarker) {
		t.Errorf("both: Scan %v, Write %v, want the marker from the forwarded body", res.Sessions[sessA].Labels, lines[0].Cortex.Labels)
	}
	f.RequestBody = RequestOriginal
	ol, oout := writeLines(t, a, f)
	if len(ol) != 1 || ol[0].Cortex.Capture != "undecodable" || string(ol[0].Request) != "null" || ol[0].Cortex.OriginalRequestCapture != "" {
		t.Errorf("original: %s", oout)
	}
	f.RequestBody = RequestForwarded
	dl, dout := writeLines(t, a, f)
	if len(dl) != 1 || dl[0].Cortex.Capture != "" || !strings.Contains(string(dl[0].Request), "compacted") {
		t.Errorf("default: %s", dout)
	}
}

// A gzip client's request that a plugin emptied: the empty forwarded body has nothing to decode,
// so both writes it (null) beside the client's body and the response, as original does, rather
// than withholding the line as undecodable (from the review).
func TestWrite_RequestBodyEmptiedGzipRequest(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte(`{"messages":[{"role":"user","content":"made-up question"}]}`))
	_ = zw.Close()
	a := withArchive(t, func(s *session.Store) {
		inf := &pipeline.InferenceExtension{Model: "claude-x"}
		s.AppendCapture(sessA, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest, RequestID: "r1",
			HTTPPath: "/v1/messages", Inference: inf},
			&pipeline.RequestCapture{Original: gz.Bytes(), Forwarded: []byte{}, Header: http.Header{"Content-Encoding": {"gzip"}}})
		s.AppendCapture(sessA, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionResponse, RequestID: "r1", Inference: inf},
			&pipeline.RequestCapture{Response: &pipeline.ResponseCapture{Status: 200, Body: []byte(`{"content":[{"type":"text","text":"made-up answer"}]}`)}})
	})
	for _, rb := range []RequestBody{RequestForwarded, RequestOriginal, RequestBoth} {
		lines, out := writeLines(t, a, Filter{Sessions: []string{sessA}, Identity: testConfig(t), RequestBody: rb})
		if len(lines) != 1 || lines[0].Cortex.Capture != "" || !strings.Contains(out, "made-up answer") {
			t.Errorf("%s: %s", rb, out)
		}
		if rb == RequestBoth && (string(lines[0].Request) != "null" || !strings.Contains(string(lines[0].Cortex.OriginalRequest), "made-up question")) {
			t.Errorf("both: %s", out)
		}
	}
}

// An empty client's body labelled gzip that no plugin rewrote is not the emptied forwarded body
// above: it is read with its headers, fails, and its line is withheld as undecodable under every
// choice, as before #2592 (from #2592's review). Scan reads nothing of it either.
func TestWrite_RequestBodyEmptyGzipOriginalNotRewritten(t *testing.T) {
	a := withArchive(t, func(s *session.Store) {
		inf := &pipeline.InferenceExtension{Model: "claude-x"}
		s.AppendCapture(sessA, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest, RequestID: "r1",
			HTTPPath: "/v1/messages", Inference: inf},
			&pipeline.RequestCapture{Original: []byte{}, Header: http.Header{"Content-Encoding": {"gzip"}}})
		s.AppendCapture(sessA, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionResponse, RequestID: "r1", Inference: inf},
			&pipeline.RequestCapture{Response: &pipeline.ResponseCapture{Status: 200,
				Body: []byte(`{"content":[{"type":"text","text":"Example Confidential answer"}]}`)}})
	})
	labels := LabelConfig{Markers: []string{"Example Confidential"}}
	for _, rb := range []RequestBody{RequestForwarded, RequestOriginal, RequestBoth} {
		f := Filter{Sessions: []string{sessA}, Identity: testConfig(t), Labels: labels, RequestBody: rb}
		lines, out := writeLines(t, a, f)
		if len(lines) != 1 || lines[0].Cortex.Capture != "undecodable" || string(lines[0].Response) != "null" ||
			strings.Contains(out, "answer") {
			t.Errorf("%s: %s", rb, out)
		}
		res, err := Scan(context.Background(), a, f)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Sessions[sessA].Labels) != 0 {
			t.Errorf("%s: Scan labelled a withheld line: %v", rb, res.Sessions[sessA].Labels)
		}
	}
}

// A line whose client's body is marked and whose response cannot be read counts once, as one
// with a missing response does.
func TestWrite_RequestBodyMarkedOriginalAndUndecodableResponse(t *testing.T) {
	a := withArchive(t, func(s *session.Store) {
		inf := &pipeline.InferenceExtension{Model: "claude-x"}
		s.AppendCapture(sessA, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest, RequestID: "r1",
			HTTPPath: "/v1/messages", Inference: inf}, &pipeline.RequestCapture{Forwarded: []byte(fwdBody)})
		s.AppendCapture(sessA, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionResponse, RequestID: "r1", Inference: inf},
			&pipeline.RequestCapture{Response: &pipeline.ResponseCapture{Status: 200, Body: []byte("not gzip"),
				Header: http.Header{"Content-Encoding": {"gzip"}}}})
	})
	var out bytes.Buffer
	st, err := Write(a, &out, Filter{Sessions: []string{sessA}, Identity: testConfig(t), RequestBody: RequestBoth})
	if err != nil {
		t.Fatal(err)
	}
	lines := exportLines(t, out.Bytes())
	if st.MissingCapture != 1 || len(lines) != 1 || lines[0].Cortex.Capture != "undecodable" || lines[0].Cortex.OriginalRequestCapture != "missing" {
		t.Errorf("MissingCapture %d: %s", st.MissingCapture, out.String())
	}
}

func TestParseRequestBody(t *testing.T) {
	for in, want := range map[string]RequestBody{"": RequestForwarded, "forwarded": RequestForwarded, "original": RequestOriginal, "both": RequestBoth} {
		if got, err := ParseRequestBody(in); err != nil || got != want {
			t.Errorf("%q: %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"Original", "raw", "both ", "translated"} {
		if _, err := ParseRequestBody(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}
