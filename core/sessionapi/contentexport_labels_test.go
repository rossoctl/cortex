package sessionapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/rossoctl/cortex/core/contentexport"
)

// The content export ends on a trailer with its label summary: which checks were on, and each
// labelled session's labels. s1's calls record no host, so with a gateway listed they are outside;
// its request holds a listed client's name. With no lists every check is off and nothing is named.
func TestContentExport_LabelsTrailer(t *testing.T) {
	type summary struct {
		GatewayCheck, MarkerCheck, ClientCheck bool
		Sessions                               map[string][]string
	}
	get := func(t *testing.T, dir string) summary {
		t.Helper()
		ts := contentExportServerWithLists(t, dir)
		resp, err := http.Get(ts.URL + "/v1/content-export?session=s1")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			t.Fatal(err)
		}
		var s summary
		if v := resp.Trailer.Get(labelsTrailer); json.Unmarshal([]byte(v), &s) != nil {
			t.Fatalf("status %d, trailer %q", resp.StatusCode, v)
		}
		return s
	}
	dir := t.TempDir()
	for name, text := range map[string]string{
		"export-gateways.txt": "gw.example.net\n",
		"export-markers.txt":  "Example Confidential\n",
		"export-clients.txt":  cePass + "\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s := get(t, dir)
	if !s.GatewayCheck || !s.MarkerCheck || !s.ClientCheck ||
		!slices.Equal(s.Sessions["s1"], []string{"client-name", "outside-gateway"}) || len(s.Sessions) != 1 {
		t.Errorf("with lists: %+v", s)
	}
	if s := get(t, t.TempDir()); s.GatewayCheck || s.MarkerCheck || s.ClientCheck || s.Sessions != nil {
		t.Errorf("with no lists: %+v", s)
	}
}

// GET /v1/content-labels gives each session's calls and labels with no content, for every
// session when none is named; it is served only to this machine, like the export.
func TestContentLabels_Route(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "export-clients.txt"), []byte(cePass+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ts := contentExportServerWithLists(t, dir)
	code, body := getBody(t, ts.URL+"/v1/content-labels")
	var res struct {
		ClientCheck bool
		Sessions    map[string]struct {
			Calls  int
			Labels []string
		}
	}
	if code != http.StatusOK || json.Unmarshal(body, &res) != nil || !res.ClientCheck ||
		res.Sessions["s1"].Calls != 4 || !slices.Equal(res.Sessions["s1"].Labels, []string{"client-name"}) {
		t.Errorf("%d %s", code, body)
	}
	if bytes.Contains(body, []byte(cePass)) || bytes.Contains(body, []byte(ceKey)) {
		t.Errorf("content in the answer: %s", body)
	}
	if code, _ := getBody(t, ts.URL+"/v1/content-labels?session=nope"); code != http.StatusBadRequest {
		t.Errorf("unknown session: %d", code)
	}
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/content-labels", nil)
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("a forwarded request got %d", resp.StatusCode)
	}
}

// Many labelled sessions keep the trailer small enough for Go's client, which fails the whole
// body past a 4 KiB trailer (from the hostile review): the count is whole, the list is cut, and
// truncated says so. A client reads the export and its trailer to the end.
// The summary counts the sessions longer than the export reads, and says nothing of them when
// none was.
func TestContentExport_SummaryCountsTruncatedSessions(t *testing.T) {
	var s struct {
		TruncatedSessions *int `json:"truncatedSessions"`
	}
	if err := json.Unmarshal([]byte(labelsSummary(contentexport.Stats{Truncated: []string{"a", "b"}})), &s); err != nil ||
		s.TruncatedSessions == nil || *s.TruncatedSessions != 2 {
		t.Errorf("two truncated: %v (%v)", s.TruncatedSessions, err)
	}
	s.TruncatedSessions = nil
	if v := labelsSummary(contentexport.Stats{}); json.Unmarshal([]byte(v), &s) != nil || s.TruncatedSessions != nil {
		t.Errorf("none truncated: %s", v)
	}
}

func TestContentExport_LabelsTrailerStaysSmall(t *testing.T) {
	st := contentexport.Stats{GatewayCheck: true, MarkerCheck: true, ClientCheck: true, LabelledSessions: map[string][]string{}}
	for i := range 500 {
		st.LabelledSessions[fmt.Sprintf("0a7c2f4e-1b3d-4e5f-8a9b-%012d", i)] = []string{"client-name", "confidential-marker", "outside-gateway"}
	}
	v := labelsSummary(st)
	var s struct {
		Labelled  int
		Sessions  map[string][]string
		Truncated bool
	}
	if err := json.Unmarshal([]byte(v), &s); err != nil || len(v) > maxTrailerBytes || s.Labelled != 500 || !s.Truncated ||
		len(s.Sessions) == 0 || len(s.Sessions) >= 500 {
		t.Fatalf("summary of %d bytes: %+v (%v)", len(v), s, err)
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Trailer", labelsTrailer)
		_, _ = w.Write([]byte("{}\n"))
		w.Header().Set(labelsTrailer, v)
	}))
	t.Cleanup(ts.Close)
	resp, err := http.Get(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil || resp.Trailer.Get(labelsTrailer) != v {
		t.Errorf("read: %v; trailer read back whole: %v", err, resp.Trailer.Get(labelsTrailer) == v)
	}
	if got := labelsSummary(contentexport.Stats{}); got != `{"gatewayCheck":false,"markerCheck":false,"clientCheck":false,"labelled":0}` {
		t.Errorf("empty summary %s", got)
	}
}
