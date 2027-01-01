package eventsexport

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/rossoctl/accountant"
	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/cortex/core/config"
	"go.opentelemetry.io/otel"
	collogpb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/protobuf/proto"
)

// writeKey writes a hash key that decodes to n bytes, hex-encoded as ensureHashKey expects, to a
// temp file, and returns its path.
func writeKey(t *testing.T, n int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hash.key")
	key := bytes.Repeat([]byte{'k'}, n)
	if err := os.WriteFile(path, []byte(hex.EncodeToString(key)), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// With no URL, Start exports nothing and returns a nil Emitter and a no-op shutdown; disabled, the
// same. This is the no-op-when-unconfigured path, which must never error.
func TestStart_NoURLExportsNothing(t *testing.T) {
	em, shutdown, err := Start(config.EventsConfig{}, "1.2.3", "", events.Names{})
	if err != nil || em != nil {
		t.Fatalf("Start = %v, %v, want no emitter and no error", em, err)
	}
	if err := shutdown(context.Background()); err != nil {
		t.Errorf("shutdown = %v", err)
	}
	off := false
	if em, _, err := Start(config.EventsConfig{Enabled: &off, URL: "https://c.example"}, "1.2.3", "", events.Names{}); em != nil || err != nil {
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
		// A hash key file that is unreadable for a reason other than "missing" (here, it is a
		// directory) still fails open: ensureHashKey only generates one when the path is ABSENT,
		// never papering over some other read error.
		{"hash key file is a directory", config.EventsConfig{URL: "https://c.example", HashKeyFile: t.TempDir(), HashKeyID: "k1"}, "1.2.3"},
		{"short hash key", config.EventsConfig{URL: "https://c.example", HashKeyFile: writeKey(t, 16), HashKeyID: "k1"}, "1.2.3"},
	} {
		em, shutdown, err := Start(c.cfg, c.ver, "", events.Names{})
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
	em, shutdown, err := Start(cfg, "1.2.3", "", events.Names{})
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

// Start succeeds on a first run with no hash_key_file yet: this is the fresh-install case (a new
// --local config, or "cortex setup" on a machine with no prior key), not a misconfiguration, so it
// generates and persists one rather than failing open like every other hash-key problem does.
func TestStart_GeneratesHashKeyOnFirstRun(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "events-hash.key")
	cfg := config.EventsConfig{URL: srv.URL, HashKeyFile: path, HashKeyID: "cortex.test"}
	em, shutdown, err := Start(cfg, "1.2.3", "", events.Names{})
	if err != nil || em == nil {
		t.Fatalf("Start = %v, %v, want an emitter and no error", em, err)
	}
	if err := shutdown(context.Background()); err != nil {
		t.Errorf("shutdown = %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the generated hash key was not persisted at %s: %v", path, err)
	}
}

// ensureHashKey hex-decodes the file and trims a trailing newline first, so a key written with a
// text editor -- or with `openssl rand -hex 48 > path` -- works, and refuses a key below the
// floor or one that is not valid hex.
func TestEnsureHashKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "k")
	key := bytes.Repeat([]byte{0xab}, 32)
	if err := os.WriteFile(path, append([]byte(hex.EncodeToString(key)), '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := ensureHashKey(path)
	if err != nil {
		t.Fatalf("ensureHashKey = %v", err)
	}
	if !bytes.Equal(b, key) {
		t.Errorf("key = %x, want %x (trailing newline trimmed, hex decoded)", b, key)
	}
	if _, err := ensureHashKey(""); err == nil {
		t.Error("empty path was accepted")
	}
	notHex := filepath.Join(t.TempDir(), "k")
	if err := os.WriteFile(notHex, []byte(strings.Repeat("z", 64)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureHashKey(notHex); err == nil {
		t.Error("a non-hex key file was accepted")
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
		}, ver, "", events.Names{})
		if err != nil || em == nil {
			t.Errorf("version %q: Start = %v, %v, want an emitter and no error", ver, em, err)
		}
		if err := shutdown(context.Background()); err != nil {
			t.Errorf("version %q: shutdown = %v", ver, err)
		}
	}
}

// ensureHashKey refuses a key shorter than minHashKeyLen, existing or freshly generated.
func TestEnsureHashKey_TooShort(t *testing.T) {
	path := filepath.Join(t.TempDir(), "k")
	key := bytes.Repeat([]byte{0xab}, minHashKeyLen-1)
	if err := os.WriteFile(path, []byte(hex.EncodeToString(key)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureHashKey(path); err == nil {
		t.Error("a too-short key was accepted")
	}
}

// A missing hash_key_file is not an error: ensureHashKey generates one, persists it 0600 under a
// directory it creates if needed, and a second call reads back the SAME bytes rather than
// generating a new key every restart.
func TestEnsureHashKey_GeneratesAndPersistsWhenMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "events-hash.key")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("precondition: %s already exists", path)
	}
	first, err := ensureHashKey(path)
	if err != nil {
		t.Fatalf("ensureHashKey (generate) = %v", err)
	}
	if len(first) < minHashKeyLen {
		t.Errorf("generated key is %d bytes, want at least %d", len(first), minHashKeyLen)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("generated key was not persisted: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", fi.Mode().Perm())
	}
	second, err := ensureHashKey(path)
	if err != nil {
		t.Fatalf("ensureHashKey (reload) = %v", err)
	}
	if string(first) != string(second) {
		t.Error("a second call generated a different key instead of reading back the persisted one")
	}
}

// writeHashKey/ensureHashKey must round-trip exactly even when the raw key's last byte is a CR or
// LF: hex-encoding (not raw bytes) is what makes trimming safe on reload. Before that fix, about
// 1 in 128 generated keys came back shorter -- and so different -- on the next restart.
func TestWriteHashKey_RoundTripsKeysEndingInNewline(t *testing.T) {
	for _, last := range []byte{'\n', '\r'} {
		key := append(bytes.Repeat([]byte{0x5a}, hashKeyGenLen-1), last)
		path := filepath.Join(t.TempDir(), "k")
		if err := writeHashKey(path, key); err != nil {
			t.Fatalf("writeHashKey = %v", err)
		}
		got, err := ensureHashKey(path)
		if err != nil {
			t.Fatalf("ensureHashKey = %v", err)
		}
		if !bytes.Equal(got, key) {
			t.Errorf("last byte %#x: key = %x, want %x", last, got, key)
		}
	}
}

// EmitterOptions turns on events.WithPrefixAtMessages when prefixAtMessages is true, and leaves
// it off when false. The option's own wire-level effect on a real request is accountant's to
// test (events#243); this only checks Start/EmitterOptions build a valid Emitter either way, and
// that the option list's length differs by exactly one entry (events.WithPrefixAtMessages),
// mirroring context-guru's own TestStartPrefixAtMessagesBuildsEmitter (context-guru#1842).
func TestEmitterOptions_PrefixAtMessages(t *testing.T) {
	on := EmitterOptions(events.Names{}, true)
	off := EmitterOptions(events.Names{}, false)
	if len(on) != len(off)+1 {
		t.Fatalf("len(on)=%d, len(off)=%d, want on to carry exactly one more option", len(on), len(off))
	}
}

// Start builds a valid Emitter whether events.prefix_at_messages is on (the Cortex default) or
// explicitly off.
func TestStart_PrefixAtMessagesEitherWayBuildsEmitter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	off := false
	for _, c := range []struct {
		name string
		cfg  config.EventsConfig
	}{
		{"default (on)", config.EventsConfig{URL: srv.URL, HashKeyFile: writeKey(t, 32), HashKeyID: "k1"}},
		{"explicit off", config.EventsConfig{URL: srv.URL, HashKeyFile: writeKey(t, 32), HashKeyID: "k1", PrefixAtMessages: &off}},
	} {
		em, shutdown, err := Start(c.cfg, "1.2.3", "", events.Names{})
		if err != nil || em == nil {
			t.Fatalf("%s: Start = %v, %v, want an emitter and no error", c.name, em, err)
		}
		if err := shutdown(context.Background()); err != nil {
			t.Errorf("%s: shutdown = %v", c.name, err)
		}
	}
}

// Start registers the Emitter's ExportErrorHandler as the GLOBAL OTel error handler (#2630), so
// otel.Handle counts into the final accountant.stats snapshot's stats.export_errors, the same as a
// real export failure would. Without this registration, stats.export_errors stays 0 forever: this
// is the bug #2630 reports. It also keeps the WARN log the OTel SDK's own default handler used to
// give on each failure (review round 1, must-fix #2): the count alone would go silent during a
// collector outage, since the shutdown snapshot that carries it exports to the very collector
// that is failing.
func TestStart_RegistersExportErrorHandler(t *testing.T) {
	prev := otel.GetErrorHandler()
	t.Cleanup(func() { otel.SetErrorHandler(prev) })
	logs := captureLogs(t)

	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading the export body: %v", err)
		}
		body = b
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := config.EventsConfig{
		URL:         srv.URL,
		HashKeyFile: writeKey(t, 32),
		HashKeyID:   "k1",
	}
	em, shutdown, err := Start(cfg, "1.2.3", "", events.Names{})
	if err != nil || em == nil {
		t.Fatalf("Start = %v, %v, want an emitter and no error", em, err)
	}

	// Simulate two export failures the way the OTel SDK itself reports one: through the global
	// handler Start registered, not through the Emitter directly. The second, inside the same
	// minute, must still count but must NOT log again (the rate limit).
	otel.Handle(errors.New("simulated export failure 1"))
	otel.Handle(errors.New("simulated export failure 2"))

	if n := logs.count(slog.LevelWarn, "events export: an OTel error was reported"); n != 1 {
		t.Errorf("WARN log count = %d, want 1 (the second failure is within the same minute, so it must not log again): %s", n, logs.all())
	}

	// Close's final accountant.stats snapshot (docs/events/events.md §6.11) is where
	// stats.export_errors becomes observable. Shutdown flushes it to srv.
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown = %v", err)
	}

	got, ok := statsExportErrors(t, body)
	if !ok {
		t.Fatalf("no accountant.stats record with a stats.export_errors attribute was exported; body = %x", body)
	}
	if got != 2 {
		t.Errorf("stats.export_errors = %d, want 2 (both failures counted, even though only the first logged)", got)
	}
}

// records captures slog records at INFO and above, mirroring core/accounting/push's push_test.go
// helper of the same name (a different package, so it is not shared code).
type records struct {
	mu   sync.Mutex
	list []slog.Record
}

func (r *records) Enabled(context.Context, slog.Level) bool { return true }
func (r *records) Handle(_ context.Context, rec slog.Record) error {
	r.mu.Lock()
	r.list = append(r.list, rec)
	r.mu.Unlock()
	return nil
}
func (r *records) WithAttrs([]slog.Attr) slog.Handler { return r }
func (r *records) WithGroup(string) slog.Handler      { return r }

func (r *records) count(level slog.Level, contains string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, rec := range r.list {
		if rec.Level == level && strings.Contains(rec.Message, contains) {
			n++
		}
	}
	return n
}

func (r *records) all() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var b strings.Builder
	for _, rec := range r.list {
		b.WriteString(rec.Message)
		rec.Attrs(func(a slog.Attr) bool { b.WriteString(" " + a.String()); return true })
		b.WriteString("\n")
	}
	return b.String()
}

func captureLogs(t *testing.T) *records {
	t.Helper()
	r := &records{}
	old := slog.Default()
	slog.SetDefault(slog.New(r))
	t.Cleanup(func() { slog.SetDefault(old) })
	return r
}

// statsExportErrors decodes an OTLP/HTTP logs export request body (protobuf, otlploghttp's
// default encoding) and returns the stats.export_errors attribute of the accountant.stats record
// in it, and whether one was found.
func statsExportErrors(t *testing.T, body []byte) (int64, bool) {
	t.Helper()
	var req collogpb.ExportLogsServiceRequest
	if err := proto.Unmarshal(body, &req); err != nil {
		t.Fatalf("decoding the OTLP logs export request: %v", err)
	}
	for _, rl := range req.GetResourceLogs() {
		for _, sl := range rl.GetScopeLogs() {
			for _, rec := range sl.GetLogRecords() {
				if rec.GetEventName() != "accountant.stats" {
					continue
				}
				for _, kv := range rec.GetAttributes() {
					if kv.GetKey() == "stats.export_errors" {
						return kv.GetValue().GetIntValue(), true
					}
				}
			}
		}
	}
	return 0, false
}

// extraAttr is statsExportErrors' general form: the string value of key on the first record named
// eventName, and whether one was found.
func extraAttr(t *testing.T, body []byte, eventName, key string) (string, bool) {
	t.Helper()
	var req collogpb.ExportLogsServiceRequest
	if err := proto.Unmarshal(body, &req); err != nil {
		t.Fatalf("decoding the OTLP logs export request: %v", err)
	}
	for _, rl := range req.GetResourceLogs() {
		for _, sl := range rl.GetScopeLogs() {
			for _, rec := range sl.GetLogRecords() {
				if rec.GetEventName() != eventName {
					continue
				}
				for _, kv := range rec.GetAttributes() {
					if kv.GetKey() == key {
						return kv.GetValue().GetStringValue(), true
					}
				}
			}
		}
	}
	return "", false
}

// Start appends extraOpts after its own EmitterOptions (the doc comment on Start's extraOpts
// parameter): a host-specific declaration such as cgevents.ThreadKindExtra()
// (core/plugins/all.ContextGuruEventOptions) reaches the Emitter this way, since this package may
// not import context-guru itself. A generic probe extra stands in for that real one here, so this
// test needs no context-guru dependency.
func TestStart_AppliesExtraOpts(t *testing.T) {
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading the export body: %v", err)
		}
		body = b
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	cfg := config.EventsConfig{URL: srv.URL, HashKeyFile: writeKey(t, 32), HashKeyID: "k1"}
	em, shutdown, err := Start(cfg, "1.2.3", "", events.Names{}, events.WithExtra("probe", events.Enum("v1")))
	if err != nil || em == nil {
		t.Fatalf("Start = %v, %v, want an emitter and no error", em, err)
	}
	em.Request(events.Request{
		Meta:   accountant.RequestMeta{RequestID: "r1", Session: "s1"},
		Thread: accountant.Thread{ID: "main"},
		Extra:  map[string]any{"probe": "v1"},
	})
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown = %v", err)
	}
	got, ok := extraAttr(t, body, "accountant.request", "x.cortex.probe")
	if !ok {
		t.Fatalf("x.cortex.probe is absent: extraOpts was not applied (the probe extra was not declared)")
	}
	if got != "v1" {
		t.Errorf("x.cortex.probe = %q, want %q", got, "v1")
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
