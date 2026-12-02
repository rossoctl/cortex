package sessionapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
	"github.com/rossoctl/cortex/core/session/archive"
)

// doStopRecording sends DELETE /v1/sessions/{id}?norecord=<value>, with edit applied.
func doStopRecording(t *testing.T, base, id, value string, edit func(*http.Request)) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodDelete, base+"/v1/sessions/"+url.PathEscape(id)+"?norecord="+url.QueryEscape(value), nil)
	if err != nil {
		t.Fatal(err)
	}
	if edit != nil {
		edit(req)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// noRecordOf decodes the answer's noRecord.
func noRecordOf(t *testing.T, b []byte) bool {
	t.Helper()
	var c struct {
		NoRecord bool `json:"noRecord"`
	}
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatalf("decode %s: %v", b, err)
	}
	return c.NoRecord
}

// listedNoRecord reports the live list's noRecord for id.
func listedNoRecord(t *testing.T, base, id string) (bool, bool) {
	t.Helper()
	for _, s := range getList(t, base+"/v1/sessions").Sessions {
		if s.ID == id {
			return s.NoRecord, true
		}
	}
	return false, false
}

// Stopping a session's recording erases it, on the same unauthenticated API as the erase, so the
// erase's four guards hold for it too: a page the user visits, or a proxy not bound to loopback
// only, can neither erase a session nor silence it.
func TestHandleDeleteNoRecord_Guards(t *testing.T) {
	for _, tc := range []struct {
		name    string
		allowed bool
		edit    func(*http.Request)
		want    int
	}{
		{"loopback, no origin", true, nil, http.StatusOK},
		{"a rebound name", true, func(r *http.Request) { r.Host = "evil.example:9094" }, http.StatusForbidden},
		{"a browser's origin", true, func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }, http.StatusForbidden},
		{"not bound to loopback only", false, nil, http.StatusForbidden},
		{"POST, which needs no preflight", true, func(r *http.Request) { r.Method = http.MethodPost }, http.StatusMethodNotAllowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, store := newTestServer(t, WithClearAllowed(tc.allowed))
			store.Append("s1", pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest})
			store.Append("s2", pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest})
			code, body := doStopRecording(t, ts.URL, "s1", "1", tc.edit)
			if code != tc.want {
				t.Fatalf("= %d %s, want %d", code, body, tc.want)
			}
			// After the request, the session's next call shows whether it was silenced.
			store.Append("s1", pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest})
			silenced, _ := listedNoRecord(t, ts.URL, "s1")
			if silenced != (tc.want == http.StatusOK) {
				t.Fatalf("status %d but silenced=%v", code, silenced)
			}
			if nr, ok := listedNoRecord(t, ts.URL, "s2"); !ok || nr {
				t.Fatalf("s2: listed %v, noRecord %v; want it untouched", ok, nr)
			}
		})
	}
}

// Only "1" or "true" stops a recording. Any other value is a 400 that erases nothing: a typo must
// not erase a session and leave it recording.
func TestHandleDeleteNoRecord_ABadValueErasesNothing(t *testing.T) {
	for _, v := range []string{"yes", "0", "on", ""} {
		ts, store := newTestServer(t, WithClearAllowed(true))
		store.Append("s1", pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest})
		if code, b := doStopRecording(t, ts.URL, "s1", v, nil); code != http.StatusBadRequest {
			t.Fatalf("norecord=%q = %d %s, want 400", v, code, b)
		}
		if store.View("s1") == nil {
			t.Fatalf("norecord=%q erased the session", v)
		}
	}
	// The key in another case would be a plain erase that leaves the session recording; an id no
	// session-id header can carry would be marked while its calls are filed elsewhere (from the
	// hostile review).
	for _, path := range []string{"/v1/sessions/s1?noRecord=1", "/v1/sessions/" + strings.Repeat("a", session.MaxSessionIDLen+1) + "?norecord=1",
		"/v1/sessions/s%01x?norecord=1"} {
		ts, store := newTestServer(t, WithClearAllowed(true))
		store.Append("s1", pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest})
		req, _ := http.NewRequest(http.MethodDelete, ts.URL+path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || store.View("s1") == nil {
			t.Fatalf("%.60s = %d (s1 held: %v), want 400 and nothing erased", path, resp.StatusCode, store.View("s1") != nil)
		}
	}
	for _, v := range []string{"1", "true", "TRUE"} {
		ts, store := newTestServer(t, WithClearAllowed(true))
		store.Append("s1", pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest})
		if code, b := doStopRecording(t, ts.URL, "s1", v, nil); code != http.StatusOK || !noRecordOf(t, b) {
			t.Fatalf("norecord=%q = %d %s, want 200 with noRecord", v, code, b)
		}
	}
}

// The erase and the opt-out in one step: what the archive held is gone, the opt-out mark survives
// the erase (a plain delete removes it), and the session's later calls, which carry no flag, are
// withheld. The live list marks it. An import is refused while the mark lives.
func TestHandleDeleteNoRecord_ErasesAndKeepsWithholding(t *testing.T) {
	ts, store, a := restarted(t, WithClearAllowed(true))
	store.Append("s1", pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest})
	code, b := doStopRecording(t, ts.URL, "s1", "1", nil)
	if code != http.StatusOK || !noRecordOf(t, b) {
		t.Fatalf("= %d %s, want 200 with noRecord", code, b)
	}
	if c := decodeClear(t, b); c.Sessions != 1 || c.ArchivedSessions != 1 || c.Bytes <= 0 {
		t.Fatalf("= %+v, want 1 in memory and 1 on disk with its bytes", c)
	}
	for range 3 {
		store.Append("s1", pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest, Host: "llm.example"})
	}
	if nr, ok := listedNoRecord(t, ts.URL, "s1"); !ok || !nr {
		t.Fatalf("the live list: listed %v, noRecord %v; want it listed, not recorded", ok, nr)
	}
	// An import is refused, with or without replace. Decided on the writer after every event
	// queued before it, so it is also the barrier for the checks below.
	for _, replace := range []bool{false, true} {
		err := a.WriteSession("s1", []model.SessionEvent{{At: time.Now(), Phase: model.SessionRequest}}, replace)
		if !errors.Is(err, archive.ErrLive) {
			t.Fatalf("import (replace %v) = %v, want ErrLive", replace, err)
		}
	}
	sum, ok := a.Lookup("s1")
	if !ok || !sum.NoRecord || sum.EventCount != 0 {
		t.Fatalf("archive: %+v (held %v), want a marker with no events", sum, ok)
	}
	if _, ok := a.Lookup("old"); !ok {
		t.Fatal("stopping s1 erased another session")
	}
}

// A session the proxy has not seen yet can be stopped ahead of its first call: no 404, the mark is
// set, and its calls are withheld. A bucket that is not one conversation's (default, pending) is
// never withheld: the route erases it as a plain delete does.
func TestHandleDeleteNoRecord_UnseenAndSharedBuckets(t *testing.T) {
	ts, store, a := restarted(t, WithClearAllowed(true))
	code, b := doStopRecording(t, ts.URL, "fresh", "1", nil)
	if code != http.StatusOK || !noRecordOf(t, b) {
		t.Fatalf("fresh = %d %s, want 200 with noRecord", code, b)
	}
	store.Append("fresh", pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest})
	_ = a.WriteSession("barrier", []model.SessionEvent{{At: time.Now(), Phase: model.SessionRequest}}, false)
	if sum, ok := a.Lookup("fresh"); !ok || !sum.NoRecord || sum.EventCount != 0 {
		t.Fatalf("fresh in the archive: %+v (held %v), want a marker with no events", sum, ok)
	}
	for _, id := range []string{"default", "pending:bob-shell"} {
		store.Append(id, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest})
		code, b := doStopRecording(t, ts.URL, id, "1", nil)
		if code != http.StatusOK || noRecordOf(t, b) {
			t.Fatalf("%s = %d %s, want 200 without noRecord", id, code, b)
		}
		store.Append(id, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest})
		if nr, _ := listedNoRecord(t, ts.URL, id); nr {
			t.Fatalf("%s was silenced", id)
		}
	}
}
