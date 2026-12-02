package eventsexport

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/core/config"
)

// writeKey writes a hash key of n bytes to a temp file and returns its path.
func writeKey(t *testing.T, n int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hash.key")
	if err := os.WriteFile(path, []byte(strings.Repeat("k", n)), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// With no URL, Start exports nothing and returns a nil Emitter and a no-op shutdown; disabled, the
// same. This is the no-op-when-unconfigured path, which must never error.
func TestStart_NoURLExportsNothing(t *testing.T) {
	em, shutdown, err := Start(config.EventsConfig{}, "1.2.3", "")
	if err != nil || em != nil {
		t.Fatalf("Start = %v, %v, want no emitter and no error", em, err)
	}
	if err := shutdown(context.Background()); err != nil {
		t.Errorf("shutdown = %v", err)
	}
	off := false
	if em, _, err := Start(config.EventsConfig{Enabled: &off, URL: "https://c.example"}, "1.2.3", ""); em != nil || err != nil {
		t.Errorf("disabled Start = %v, %v, want nothing", em, err)
	}
}

// Start fails open on every misconfiguration: it returns an error, which the caller turns into a
// WARN and no export, and the proxy runs. The error never carries the token or the key bytes.
func TestStart_FailsOpen(t *testing.T) {
	goodKey := writeKey(t, 32)
	for _, c := range []struct {
		name string
		cfg  config.EventsConfig
		ver  string
	}{
		{"bad url", config.EventsConfig{URL: "http://collector.example.com", HashKeyFile: goodKey, HashKeyID: "k1"}, "1.2.3"},
		{"no hash key file", config.EventsConfig{URL: "https://c.example", HashKeyID: "k1"}, "1.2.3"},
		{"missing hash key file", config.EventsConfig{URL: "https://c.example", HashKeyFile: filepath.Join(t.TempDir(), "nope"), HashKeyID: "k1"}, "1.2.3"},
		{"short hash key", config.EventsConfig{URL: "https://c.example", HashKeyFile: writeKey(t, 16), HashKeyID: "k1"}, "1.2.3"},
		{"bad version", config.EventsConfig{URL: "https://c.example", HashKeyFile: goodKey, HashKeyID: "k1"}, "dev"},
	} {
		em, shutdown, err := Start(c.cfg, c.ver, "")
		if err == nil || em != nil {
			t.Errorf("%s: Start = %v, %v, want an error and no emitter", c.name, em, err)
		}
		// Shutdown is always safe to call, even on the error path.
		if err := shutdown(context.Background()); err != nil {
			t.Errorf("%s: shutdown = %v", c.name, err)
		}
	}
}

// A well-formed config builds a real Emitter, and shutdown flushes the final stats record and
// stops cleanly. The collector is a loopback httptest server (http to a loopback host is allowed),
// so Emitter.Close's final accountant.stats snapshot has somewhere to go.
func TestStart_BuildsEmitter(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK) // an empty 200; the OTLP logs exporter tolerates an empty body
	}))
	defer srv.Close()
	cfg := config.EventsConfig{
		URL:         srv.URL,
		Token:       "s3cret",
		HashKeyFile: writeKey(t, 32),
		HashKeyID:   "cortex.test",
	}
	em, shutdown, err := Start(cfg, "1.2.3", "")
	if err != nil || em == nil {
		t.Fatalf("Start = %v, %v, want an emitter and no error", em, err)
	}
	if err := shutdown(context.Background()); err != nil {
		t.Errorf("shutdown = %v", err)
	}
	if gotAuth != "Bearer s3cret" {
		t.Errorf("Authorization = %q, want %q", gotAuth, "Bearer s3cret")
	}
}

// loadHashKey trims one trailing newline, so a key written by a text editor works, and refuses a
// key below the floor.
func TestLoadHashKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "k")
	if err := os.WriteFile(path, append([]byte(strings.Repeat("a", 32)), '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := loadHashKey(path)
	if err != nil {
		t.Fatalf("loadHashKey = %v", err)
	}
	if len(b) != 32 {
		t.Errorf("len = %d, want 32 (trailing newline trimmed)", len(b))
	}
	if _, err := loadHashKey(""); err == nil {
		t.Error("empty path was accepted")
	}
}

// endpointURL appends /v1/logs once.
func TestEndpointURL(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"https://c.example", "https://c.example/v1/logs"},
		{"https://c.example/", "https://c.example/v1/logs"},
		{"https://c.example/v1/logs", "https://c.example/v1/logs"},
	} {
		if got := endpointURL(c.in); got != c.want {
			t.Errorf("endpointURL(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
