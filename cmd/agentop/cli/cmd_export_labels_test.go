package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/cmd/agentop/apiclient"
)

// After the export, agentop names the labelled sessions with their labels, and every check that
// was off, from the export's trailer.
func TestExportContent_PrintsLabels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Trailer", apiclient.ContentExportLabelsTrailer)
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = w.Write([]byte(`{"cortex":{}}` + "\n"))
		w.Header().Set(apiclient.ContentExportLabelsTrailer,
			`{"gatewayCheck":true,"markerCheck":true,"clientCheck":false,"sessions":{"s2":["outside-gateway"],"s1":["client-name","confidential-marker"]}}`)
	}))
	t.Cleanup(srv.Close)
	out := filepath.Join(t.TempDir(), "x.jsonl")
	var stdout, stderr bytes.Buffer
	if code := runExportContent([]string{"--session", "s1,s2", "--endpoint", srv.URL, "--out", out}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	got := stderr.String()
	for _, want := range []string{
		"client check off: no client is listed (export-clients.txt",
		"2 labelled sessions:",
		"    s1  client-name, confidential-marker\n    s2  outside-gateway\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "gateway check off") || strings.Contains(got, "marking check off") {
		t.Errorf("a check that was on is said to be off:\n%s", got)
	}
	if b, err := os.ReadFile(out); err != nil || !bytes.Contains(b, []byte(`{"cortex":{}}`)) {
		t.Errorf("the export file: %q, %v", b, err)
	}
}

// With every check off, agentop says so for each, and does not claim no session is labelled.
func TestPrintExportLabels_AllOff(t *testing.T) {
	var b bytes.Buffer
	printExportLabels(&b, apiclient.ExportLabels{})
	got := b.String()
	if strings.Count(got, "check off") != 3 || strings.Contains(got, "no session is labelled") {
		t.Errorf("got:\n%s", got)
	}
	b.Reset()
	printExportLabels(&b, apiclient.ExportLabels{GatewayCheck: true, MarkerCheck: true, ClientCheck: true})
	if got := b.String(); got != "  no session is labelled\n" {
		t.Errorf("all on, none labelled: %q", got)
	}
	// A summary cut to fit gives the whole count and says how many it leaves out.
	b.Reset()
	printExportLabels(&b, apiclient.ExportLabels{GatewayCheck: true, MarkerCheck: true, ClientCheck: true, Labelled: 50,
		Sessions: map[string][]string{"s1": {"client-name"}}, Truncated: true})
	if got := b.String(); !strings.Contains(got, "50 labelled sessions:") || !strings.Contains(got, "and 49 more") {
		t.Errorf("cut summary: %q", got)
	}
	// A long session is said, by count; none says nothing.
	b.Reset()
	printExportLabels(&b, apiclient.ExportLabels{GatewayCheck: true, MarkerCheck: true, ClientCheck: true, TruncatedSessions: 2})
	if got := b.String(); !strings.Contains(got, "2 sessions are longer than the export reads") || !strings.Contains(got, "truncated") {
		t.Errorf("two truncated: %q", got)
	}
}

// An export with no label summary (an older Cortex, or a proxy that dropped the trailer) says so.
func TestExportContent_NoTrailerSaysSo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"cortex":{}}` + "\n"))
	}))
	t.Cleanup(srv.Close)
	var stdout, stderr bytes.Buffer
	if code := runExportContent([]string{"--session", "s1", "--endpoint", srv.URL}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "label summary unavailable") {
		t.Errorf("stderr: %s", stderr.String())
	}
}
