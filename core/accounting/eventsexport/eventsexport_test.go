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

// normalizeVersion must accept every shape cmd/cortex's main.version actually takes (clawgenti on
// #2526): a release tag, a rolling build's "main-<sha7>", and the "dev" default. A release tag
// keeps its real version with only the leading "v" stripped; anything else gets a synthetic
// 0.0.0-prefixed version, since the schema has no room for a build identifier on its own.
func TestNormalizeVersion(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"v0.11.0", "0.11.0"},
		{"v0.12.0-rc.1", "0.12.0-rc.1"},
		{"main-4875236", "0.0.0-main.4875236"},
		{"dev", "0.0.0-dev"},
		{"1.2.3", "1.2.3"},
		{"", "0.0.0"},
	} {
		if got := normalizeVersion(c.in); got != c.want {
			t.Errorf("normalizeVersion(%q) = %q, want %q", c.in, got, c.want)
		}
		if !producerVersionPattern.MatchString(normalizeVersion(c.in)) {
			t.Errorf("normalizeVersion(%q) = %q, does not match the schema's own pattern", c.in, normalizeVersion(c.in))
		}
	}
}

// Start builds a real Emitter for every main.version shape cmd/cortex ships: a release tag, a
// rolling build and the "dev" default all normalize to something events.NewProducer accepts.
func TestStart_AcceptsRealVersionShapes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	for _, ver := range []string{"v0.11.0", "v0.12.0-rc.1", "main-4875236", "dev"} {
		em, shutdown, err := Start(config.EventsConfig{
			URL:         srv.URL,
			HashKeyFile: writeKey(t, 32),
			HashKeyID:   "k1",
		}, ver, "")
		if err != nil || em == nil {
			t.Errorf("version %q: Start = %v, %v, want an emitter and no error", ver, em, err)
		}
		if err := shutdown(context.Background()); err != nil {
			t.Errorf("version %q: shutdown = %v", ver, err)
		}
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
