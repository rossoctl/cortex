package sessionapi

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/rossoctl/cortex/core/internal/wirefixture"
)

// The labels answer and the export's headers that agentop reads are pinned by fixtures that
// agentop's tests decode too (cmd/agentop/cli/wire_fixture_test.go), so a key or a header
// renamed on one side fails a test (#2591's review). Asked with request_body=both, as the
// fixtures are.
func TestContentExport_WireFixtures(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "export-clients.txt"), []byte(cePass+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ts := contentExportServerWithLists(t, dir)
	code, body := getBody(t, ts.URL+"/v1/content-labels?request_body=both")
	if code != http.StatusOK {
		t.Fatalf("content-labels: %d %s", code, body)
	}
	wirefixture.Covers(t, "testdata/content-labels.json", body)
	// Covers checks keys and types; the client also compares this value with what it asked.
	var labels struct{ RequestBody string }
	if json.Unmarshal(body, &labels) != nil || labels.RequestBody != "both" {
		t.Errorf("content-labels requestBody: %s, want the choice asked, both", body)
	}

	raw, err := os.ReadFile("testdata/content-export-headers.json")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]string
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(ts.URL + "/v1/content-export?session=s1&request_body=both")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("content-export: %d", resp.StatusCode)
	}
	for name, v := range want {
		if got := resp.Header.Get(name); got != v {
			t.Errorf("header %s = %q, want %q as in the fixture", name, got, v)
		}
	}
	if _, ok := want[requestBodyHeader]; !ok {
		t.Errorf("the fixture does not name %s", requestBodyHeader)
	}
}
