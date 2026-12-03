package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeNoRecord answers GET /v1/sessions?archived=true with one session, s1, and every DELETE with
// answer, and records the requests it got.
func fakeNoRecord(t *testing.T, answer string) (string, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var got []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()
		if r.Method == http.MethodGet {
			w.Write([]byte(`{"sessions":[{"id":"s1","agent":"claude-code","eventCount":4,"title":"fix the test"}]}`))
			return
		}
		w.Write([]byte(answer))
	}))
	t.Cleanup(ts.Close)
	return ts.URL, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), got...) }
}

// Without --yes the command only says what it would erase, and sends no DELETE.
func TestNoRecord_WithoutYesChangesNothing(t *testing.T) {
	url, got := fakeNoRecord(t, `{"sessions":1,"archivedSessions":1,"bytes":10,"noRecord":true}`)
	var out, errb bytes.Buffer
	if code := runNoRecord([]string{"--endpoint", url, "s1"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "Would stop recording session s1 (claude-code, 4 events") ||
		!strings.Contains(out.String(), "--yes") {
		t.Fatalf("out = %q", out.String())
	}
	for _, r := range got() {
		if strings.HasPrefix(r, "DELETE") {
			t.Fatalf("sent %s without --yes", r)
		}
	}
}

// With --yes it sends one DELETE of that session with norecord=1 and says the recording stopped.
func TestNoRecord_WithYesStopsAndErases(t *testing.T) {
	url, got := fakeNoRecord(t, `{"sessions":1,"archivedSessions":1,"bytes":10,"noRecord":true}`)
	var out, errb bytes.Buffer
	if code := runNoRecord([]string{"--endpoint", url, "--yes", "s1"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if reqs := got(); len(reqs) != 1 || reqs[0] != "DELETE /v1/sessions/s1?norecord=1" {
		t.Fatalf("requests = %v", reqs)
	}
	if !strings.Contains(out.String(), "Stopped recording session s1 and erased it") {
		t.Fatalf("out = %q", out.String())
	}
}

// The flag may follow the session; an id Cortex held nothing of (most often a typo) is marked, and
// stderr says the session meant may still be recorded (from the hostile review).
func TestNoRecord_FlagAfterTheIDAndAnIDHeldNowhere(t *testing.T) {
	url, got := fakeNoRecord(t, `{"sessions":0,"archivedSessions":0,"bytes":0,"noRecord":true}`)
	var out, errb bytes.Buffer
	if code := runNoRecord([]string{"--endpoint", url, "s1x", "--yes"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if reqs := got(); len(reqs) != 1 || reqs[0] != "DELETE /v1/sessions/s1x?norecord=1" {
		t.Fatalf("requests = %v", reqs)
	}
	if strings.Contains(out.String(), "erased") || !strings.Contains(errb.String(), "mistyped") {
		t.Fatalf("out = %q, stderr = %q", out.String(), errb.String())
	}
}

// A proxy that erased without stopping (it predates the route) is a failure that says so; a
// shared bucket and a missing or extra argument are usage errors that send nothing.
func TestNoRecord_OlderProxyAndUsageErrors(t *testing.T) {
	url, got := fakeNoRecord(t, `{"sessions":1,"archivedSessions":1,"bytes":10}`)
	var out, errb bytes.Buffer
	if code := runNoRecord([]string{"--endpoint", url, "--yes", "s1"}, &out, &errb); code != 1 ||
		!strings.Contains(errb.String(), "predates stopping its recording") {
		t.Fatalf("older proxy: exit %d, stderr %q", code, errb.String())
	}
	before := len(got())
	for _, args := range [][]string{{"--yes", "default"}, {"--yes", "pending:bob-shell"}, {"--yes"}, {"--yes", "a", "b"}} {
		errb.Reset()
		if code := runNoRecord(append([]string{"--endpoint", url}, args...), &out, &errb); code != 2 {
			t.Errorf("%v: exit %d, want 2 (%s)", args, code, errb.String())
		}
	}
	if n := len(got()); n != before {
		t.Fatalf("usage errors sent %d requests", n-before)
	}
}

// The root usage advertises `cortex norecord`, so its --help must name itself that way. #2315
// rewrote every other command's text and missed this one, and nothing failed.
func TestNoRecord_HelpNamesCortex(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := runNoRecord([]string{"--help"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d, want 0; stderr:\n%s", code, stderr.String())
	}
	help := stderr.String()
	if !strings.Contains(help, "cortex norecord --yes SESSION") {
		t.Errorf("--help does not name `cortex norecord`:\n%s", help)
	}
	if strings.Contains(help, "agentop") {
		t.Errorf("--help still says agentop:\n%s", help)
	}
}
