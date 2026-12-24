package apiclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A content export the proxy refuses with a reason (a redact list it cannot read) reaches the
// person with that reason, not a bare "unexpected status 500" (from the review).
func TestContentExport_AServerErrorKeepsItsReason(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"contentexport: a redact list cannot be read: redact-names.txt (not UTF-8); save it as UTF-8"}`))
	}))
	t.Cleanup(srv.Close)
	_, err := New(srv.URL).ContentExport(context.Background(), []string{"s1"}, "", false, "")
	if err == nil || !strings.Contains(err.Error(), "redact-names.txt") || !strings.Contains(err.Error(), "status 500") {
		t.Fatalf("err = %v, want the status and the server's reason", err)
	}

	bare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("<html>bad gateway</html>"))
	}))
	t.Cleanup(bare.Close)
	if _, err := New(bare.URL).ContentExport(context.Background(), []string{"s1"}, "", false, ""); err == nil ||
		!strings.Contains(err.Error(), "unexpected status 502") || strings.Contains(err.Error(), "html") {
		t.Fatalf("err = %v, want the bare status for a body that is not the server's shape", err)
	}
}
