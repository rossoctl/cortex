package sessionapi

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/contentexport"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
	"github.com/rossoctl/cortex/core/session/archive"
)

// Secrets for the planted-secret test, assembled from pieces so none is in the source whole.
var (
	ceKey  = "sk-" + "ant-" + "api03-" + strings.Repeat("A", 26) + "-" + strings.Repeat("B", 19)
	ceGH   = "gh" + "p_" + strings.Repeat("G", 36)
	cePass = "hunter" + "22x"
)

// sseText is an Anthropic stream whose one text block is sent as the given deltas.
func sseText(deltas ...string) string {
	var b strings.Builder
	b.WriteString("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"content\":[]}}\n\n")
	b.WriteString("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
	for _, d := range deltas {
		js, _ := json.Marshal(d)
		b.WriteString("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":" + string(js) + "}}\n\n")
	}
	b.WriteString("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	return b.String()
}

// contentExportServer builds an archive with session s1 (a model call whose request and streamed
// response hold planted secrets, a second call whose response is gzipped, and a call with no
// capture) and serves it.
func contentExportServer(t *testing.T) *httptest.Server {
	t.Helper()
	return contentExportServerWithLists(t, t.TempDir())
}

// contentExportServerWithLists is contentExportServer with its redact lists read from listDir,
// and none of this machine's user, host or lists.
func contentExportServerWithLists(t *testing.T, listDir string) *httptest.Server {
	t.Helper()
	root := t.TempDir()
	a, err := archive.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	store := session.New(0, 0, 0)
	store.AddRecorder(a)
	inf := &pipeline.InferenceExtension{Model: "claude-x"}
	reqBody := `{"model":"claude-x","messages":[{"role":"user","content":"my key is ` + ceKey + `"},` +
		`{"role":"user","content":[{"type":"tool_result","content":` + mustJSON(`{"password":"`+cePass+`"}`) + `}]}]}`
	store.AppendCapture("s1", pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest, RequestID: "r1",
		HTTPPath: "/v1/messages", Inference: inf}, &pipeline.RequestCapture{Forwarded: []byte(reqBody)})
	stream := sseText("the token is ", ceGH[:15], ceGH[15:], " ok")
	store.AppendCapture("s1", pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionResponse, RequestID: "r1", Inference: inf},
		&pipeline.RequestCapture{Response: &pipeline.ResponseCapture{Status: 200,
			Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: []byte(stream)}})
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte(`{"content":[{"type":"text","text":"again ` + ceKey + `"}]}`))
	_ = zw.Close()
	store.AppendCapture("s1", pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest, RequestID: "r2",
		HTTPPath: "/v1/messages", Inference: inf}, &pipeline.RequestCapture{Forwarded: []byte(`{"model":"claude-x","messages":[]}`)})
	store.AppendCapture("s1", pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionResponse, RequestID: "r2", Inference: inf},
		&pipeline.RequestCapture{Response: &pipeline.ResponseCapture{Status: 200,
			Header: http.Header{"Content-Type": {"application/json"}, "Content-Encoding": {"gzip"}}, Body: gz.Bytes()}})
	store.AppendCapture("s1", pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest, RequestID: "r3",
		HTTPPath: "/v1/messages", Inference: inf}, &pipeline.RequestCapture{Forwarded: []byte(`{"model":"claude-x","messages":[]}`)})
	store.AppendCapture("s1", pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionResponse, RequestID: "r3", Inference: inf},
		&pipeline.RequestCapture{Response: &pipeline.ResponseCapture{Status: 200,
			Header: http.Header{"Content-Encoding": {"br"}}, Body: []byte("not-brotli " + ceKey)}})
	store.Append("s1", pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest, RequestID: "r4",
		HTTPPath: "/v1/messages", Inference: inf}) // no capture
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if a, err = archive.Open(root); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	srv := New(":0", store, WithArchive(a))
	srv.exportIdentity = contentexport.IdentityConfig{Users: []string{"nobodyhere"}, Hosts: []string{"nohost"}, ListDir: listDir}
	ts := httptest.NewServer(srv.server.Handler)
	t.Cleanup(ts.Close)
	return ts
}

// A redact list that cannot be read stops the export with an error that names the list and
// why, not a bare "archive read failed" (from the review).
func TestContentExport_AnUnreadableListIsNamed(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "redact-names.txt"), []byte{'D', 0xff, 'a'}, 0o600); err != nil {
		t.Fatal(err)
	}
	ts := contentExportServerWithLists(t, dir)
	resp, err := http.Get(ts.URL + "/v1/content-export?session=s1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct{ Error string }
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusInternalServerError || !strings.Contains(body.Error, "redact-names.txt") ||
		!strings.Contains(body.Error, "UTF-8") {
		t.Errorf("status %d, error %q: want a 500 naming redact-names.txt and the cause", resp.StatusCode, body.Error)
	}
}

// A list entry the export refuses (one with too many forms) is said, by its place in the list and
// what to do, not as "archive read failed", and its text is not sent (from the review of #2413).
func TestContentExport_ARefusedEntryIsSaid(t *testing.T) {
	// Apostrophes in every part, and a part that starts with a combining mark: its forms cannot
	// be grouped, so they pass the bound however they are counted.
	entry := strings.TrimSpace(strings.Repeat("Qu'a "+string(rune(0x301))+"Lark'a ", 4))
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "redact-names.txt"), []byte("Dana Levi\n"+entry+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ts := contentExportServerWithLists(t, dir)
	resp, err := http.Get(ts.URL + "/v1/content-export?session=s1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct{ Error string }
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusInternalServerError || !strings.Contains(body.Error, "names entry 2") ||
		!strings.Contains(body.Error, "fewer parts") || strings.Contains(body.Error, "Lark") {
		t.Errorf("status %d, error %q: want a 500 naming entry 2 and what to do, not the entry", resp.StatusCode, body.Error)
	}
}

func mustJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// exportLines GETs the content export and returns its lines, each checked to be valid JSON.
func exportLines(t *testing.T, url string) []map[string]any {
	t.Helper()
	code, body := getBody(t, url)
	if code != http.StatusOK {
		t.Fatalf("GET %s = %d %s", url, code, body)
	}
	var lines []map[string]any
	sc := bufio.NewScanner(bytes.NewReader(body))
	sc.Buffer(nil, 16<<20)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("a line is not JSON: %s", sc.Text())
		}
		lines = append(lines, m)
	}
	return lines
}

// The planted-secret test (C28): the default export holds no planted secret, in the request
// JSON, JSON in a tool result, an SSE stream split across deltas or a gzipped response; every line
// is valid JSON and the stream keeps its events. redact=none holds them all.
func TestContentExport_PlantedSecrets(t *testing.T) {
	ts := contentExportServer(t)
	_, body := getBody(t, ts.URL+"/v1/content-export?session=s1")
	for _, s := range []string{ceKey, ceGH[8:], cePass} {
		if strings.Contains(string(body), s) {
			t.Errorf("the default export leaks %q", s[:8])
		}
	}
	lines := exportLines(t, ts.URL+"/v1/content-export?session=s1")
	if len(lines) != 4 {
		t.Fatalf("%d lines, want one per model call (4)", len(lines))
	}
	if resp, _ := lines[0]["response"].(string); strings.Count(resp, "event: content_block_delta") != 4 {
		t.Errorf("the stream lost events: %q", resp)
	}
	raw := ts.URL + "/v1/content-export?session=s1&redact=none"
	_, rawBody := getBody(t, raw)
	for _, s := range []string{ceKey, ceGH[:15], cePass} {
		if !strings.Contains(string(rawBody), s) {
			t.Errorf("redact=none lacks %q", s[:6])
		}
	}
	// A call with no capture is a marked line (C24); a body in an encoding the export cannot
	// decode is withheld and marked, never exported unread.
	marks := map[string]bool{}
	for _, l := range lines {
		if c, _ := l["cortex"].(map[string]any); c != nil {
			if m, _ := c["capture"].(string); m != "" {
				marks[m] = true
			}
		}
	}
	if !marks["missing"] || !marks["undecodable"] {
		t.Errorf("capture marks = %v, want missing and undecodable", marks)
	}
}

// The content-free export carries none of the content (C4).
func TestContentExport_ContentFreeExportStaysContentFree(t *testing.T) {
	ts := contentExportServer(t)
	_, body := getBody(t, ts.URL+"/v1/export?session=s1")
	for _, s := range []string{ceKey, ceGH[:15], cePass, "my key is"} {
		if strings.Contains(string(body), s) {
			t.Errorf("/v1/export carries content: %q", s[:6])
		}
	}
}

// The route answers only a caller on this machine: a remote address, a proxied request, a
// browser and a non-loopback Host are refused.
func TestContentExport_LocalOnly(t *testing.T) {
	ts := contentExportServer(t)
	h := contentExportLocal(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	for name, tc := range map[string]struct {
		remote, host string
		header       http.Header
		want         int
	}{
		"local":              {"127.0.0.1:5000", "127.0.0.1:8080", nil, http.StatusOK},
		"local ipv6":         {"[::1]:5000", "localhost:8080", nil, http.StatusOK},
		"remote":             {"10.0.0.5:5000", "127.0.0.1:8080", nil, http.StatusForbidden},
		"remote, local Host": {"203.0.113.9:5000", "localhost", nil, http.StatusForbidden},
		"forwarded":          {"127.0.0.1:5000", "127.0.0.1:8080", http.Header{"X-Forwarded-For": {"203.0.113.9"}}, http.StatusForbidden},
		"Forwarded":          {"127.0.0.1:5000", "127.0.0.1:8080", http.Header{"Forwarded": {"for=203.0.113.9"}}, http.StatusForbidden},
		"X-Real-IP":          {"127.0.0.1:5000", "127.0.0.1:8080", http.Header{"X-Real-Ip": {"203.0.113.9"}}, http.StatusForbidden},
		"Via":                {"127.0.0.1:5000", "127.0.0.1:8080", http.Header{"Via": {"1.1 nginx"}}, http.StatusForbidden},
		"envoy":              {"127.0.0.6:5000", "127.0.0.1:8080", http.Header{"X-Envoy-Attempt-Count": {"1"}}, http.StatusForbidden},
		"CF":                 {"127.0.0.1:5000", "127.0.0.1:8080", http.Header{"Cf-Connecting-Ip": {"203.0.113.9"}}, http.StatusForbidden},
		"browser":            {"127.0.0.1:5000", "127.0.0.1:8080", http.Header{"Origin": {"https://evil.example"}}, http.StatusForbidden},
		"rebinding Host":     {"127.0.0.1:5000", "evil.example:8080", nil, http.StatusForbidden},
	} {
		r := httptest.NewRequest(http.MethodGet, "/v1/content-export?session=s1", nil)
		r.RemoteAddr, r.Host = tc.remote, tc.host
		for k, v := range tc.header {
			r.Header[k] = v
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("%s: %d, want %d", name, w.Code, tc.want)
		}
	}
	// And through the server's own mux: a forwarded request is refused there too.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/content-export?session=s1", nil)
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("through the mux: %d, want 403", resp.StatusCode)
	}
}

// The query is checked before anything is written.
func TestContentExport_Query(t *testing.T) {
	ts := contentExportServer(t)
	for path, want := range map[string]int{
		"/v1/content-export":                                       http.StatusBadRequest, // no session
		"/v1/content-export?session=nope":                          http.StatusBadRequest,
		"/v1/content-export?session=s1&format=otel":                http.StatusBadRequest,
		"/v1/content-export?session=s1&redact=maybe":               http.StatusBadRequest,
		"/v1/content-export?session=s1&since=1h&since=2h":          http.StatusBadRequest,
		"/v1/content-export?session=s1&redact=default&redact=none": http.StatusBadRequest,
		"/v1/content-export?session=%GG":                           http.StatusBadRequest,
		"/v1/content-export?session=s1&format=wire":                http.StatusOK,
	} {
		if code, body := getBody(t, ts.URL+path); code != want {
			t.Errorf("%s: %d %s, want %d", path, code, body, want)
		}
	}
}
