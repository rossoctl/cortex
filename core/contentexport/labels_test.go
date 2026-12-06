package contentexport

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
)

// A host is approved when it is a listed gateway or under one, in any case, with or without its
// port and a trailing dot; a look-alike, a listed name inside another domain, and a call with no
// host are outside. With no gateway listed the check is off.
func TestLabels_GatewayHosts(t *testing.T) {
	l, err := newLabeler("", LabelConfig{Gateways: []string{"https://gw.example.net:8443/v1", "*.models.example.org",
		"com", "*.org", "localhost", "10.0.0.5", "[2001:db8::7]"}})
	if err != nil {
		t.Fatal(err)
	}
	// The approved value is the entry that matched, never the host: a host under a listed domain
	// can name a project. A single-label entry approves nothing, and an address only itself.
	for host, want := range map[string]string{
		"gw.example.net":          "gw.example.net",
		"gw.example.net:443":      "gw.example.net",
		"GW.Example.NET.":         "gw.example.net",
		"eu.gw.example.net":       "gw.example.net",
		"a.models.example.org:80": "models.example.org",
		"models.example.org":      "models.example.org",
		"10.0.0.5:4000":           "10.0.0.5",
		"[2001:db8::7]:443":       "2001:db8::7",
		"evilgw.example.net":      "",
		"gw.example.net.evil.org": "",
		"example.net":             "",
		"attacker.com":            "",
		"x.org":                   "",
		"localhost":               "",
		"110.0.0.5":               "",
		"1.10.0.0.5":              "",
		"":                        "",
		"[::1]:8080":              "",
	} {
		approved, outside := l.gateway(host)
		if approved != want || outside != (want == "") {
			t.Errorf("%q: approved %q outside %v, want %q", host, approved, outside, want)
		}
	}
	off, err := newLabeler("", LabelConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if _, outside := off.gateway("anything.example.com"); outside || off.gatewayChecked() {
		t.Error("with no gateway listed, a host was labelled")
	}
}

// A phrase matches in any case, across any white space, a no-break space, and a line break or tab
// written as a JSON escape (once or twice escaped), and only as whole words.
func TestLabels_PhrasesMatchWholeWordsAcrossSpace(t *testing.T) {
	m := newPhraseMatcher([]string{"Example Confidential", "Globex", "Zoë Works", "HP"}, "test")
	for _, s := range []string{
		"Example Confidential",
		"Example Confidential",
		"Example　Confidential",
		"Example-Confidential",
		"Example - Confidential",
		"**Example** **Confidential**",
		"Example&nbsp;Confidential",
		"Example<br>Confidential",
		`"Example Confidential"`,
		"Example \v\f Confidential",
		`"Zo\\u00eb Works"`,
		"a report from HP.",
		"this is Example Confidential.",
		`{"text":"EXAMPLE confidential"}`,
		`{"text":"Example\nConfidential"}`,
		`{"text":"Example\\nConfidential"}`,
		"Example \t\r\n  Confidential",
		"Example Confidential",
		`"Example Confidential"`,
		`{"text":"\nExample Confidential\n"}`,
		"a globex's report",
		"(Globex)",
		"zoë works",
		`"Zoë Works"`,
	} {
		if !m.has(s) {
			t.Errorf("not matched: %q", s)
		}
	}
	for _, s := range []string{
		"Example Confidentiality",
		"NotExample Confidential",
		"Example Confident",
		"Example. Confidential",
		"hp is lower-case here",
		"HPC",
		"GlobexCorp",
		"myglobex",
		"confidential example",
		"",
	} {
		if m.has(s) {
			t.Errorf("matched: %q", s)
		}
	}
	if newPhraseMatcher([]string{"a", "  "}, "test") != nil {
		t.Error("a one-character phrase was kept")
	}
	// Text folded as the labeler folds it: a ligature from a PDF, a zero-width space or a soft
	// hyphen inside a word, a full-width letter.
	for _, s := range []string{"Example Conﬁdential", "Example Confi​dential", "Example Confi­dential", "Ｅxample Confidential"} {
		if !m.has(foldText(s)) {
			t.Errorf("not matched after folding: %q", s)
		}
	}
}

// A streamed response is checked as its deltas joined: a phrase whose words, or a word whose
// parts, arrive in separate events still labels the line.
func TestLabels_StreamedPhraseAcrossDeltas(t *testing.T) {
	l, err := newLabeler("", LabelConfig{Markers: []string{"Example Confidential"}, Clients: []string{"Globex Holdings"}})
	if err != nil {
		t.Fatal(err)
	}
	stream := splitStreamOf("Globex", " Holdings is Example Con", "fidential")
	labels := map[string]bool{}
	l.content([]byte(stream), true, labels)
	if !labels[LabelMarker] || !labels[LabelClient] {
		t.Errorf("labels %v for %q", labels, stream)
	}
}

// splitStreamOf is an Anthropic stream whose one text block is sent as deltas.
func splitStreamOf(deltas ...string) string {
	var b strings.Builder
	b.WriteString("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
	for _, d := range deltas {
		js, _ := json.Marshal(d)
		b.WriteString("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":" + string(js) + "}}\n\n")
	}
	return b.String()
}

// callAt appends one model call to host, with its request and response bodies.
func callAt(store *session.Store, id, reqID, host, reqBody, respBody string) {
	inf := &pipeline.InferenceExtension{Model: "claude-x"}
	store.AppendCapture(id, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest, RequestID: reqID,
		HTTPPath: "/v1/messages", Host: host, Inference: inf}, &pipeline.RequestCapture{Forwarded: []byte(reqBody)})
	store.AppendCapture(id, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionResponse, RequestID: reqID, Host: host, Inference: inf},
		&pipeline.RequestCapture{Response: &pipeline.ResponseCapture{Status: 200, Body: []byte(respBody)}})
}

func writeLists(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func exportLines(t *testing.T, out []byte) []Line {
	t.Helper()
	var lines []Line
	for _, raw := range bytes.Split(bytes.TrimSpace(out), []byte("\n")) {
		var l Line
		if err := json.Unmarshal(raw, &l); err != nil {
			t.Fatalf("%v: %s", err, raw)
		}
		lines = append(lines, l)
	}
	return lines
}

// Each line carries the labels its call earns, and the approved gateway's host; the stats give
// each labelled session's labels. A marking in the response, a client's name that the terms list
// also redacts, and a call outside the gateways each label their line, in a redacted export and
// in a raw one; a clean call to a gateway is not labelled. The label never carries the match.
func TestWrite_Labels(t *testing.T) {
	dir := writeLists(t, map[string]string{
		gatewaysFile:       "# approved\ngw.example.net\n",
		markersFile:        "Example Confidential\n",
		clientsFile:        "Globex Holdings\n",
		"redact-terms.txt": "Globex Holdings\n",
	})
	a := withArchive(t, func(s *session.Store) {
		callAt(s, sessA, "a1", "eu.gw.example.net:443", `{"messages":[{"role":"user","content":"hi"}]}`, `{"content":[{"type":"text","text":"ok"}]}`)
		callAt(s, sessA, "a2", "gw.example.net", `{"messages":[]}`, `{"content":[{"type":"text","text":"EXAMPLE\nconfidential: do not share"}]}`)
		callAt(s, sessB, "b1", "gw.example.net", `{"messages":[{"role":"user","content":"the globex holdings deal"}]}`, `{"content":[]}`)
		callAt(s, sessC, "c1", "api.elsewhere.example", `{"messages":[]}`, `{"content":[]}`)
	})
	for _, raw := range []bool{false, true} {
		var out bytes.Buffer
		cfg := testConfig(t)
		cfg.ListDir = dir
		st, err := Write(a, &out, Filter{Sessions: []string{sessA, sessB, sessC}, Raw: raw, Identity: cfg})
		if err != nil {
			t.Fatal(err)
		}
		lines := exportLines(t, out.Bytes())
		if len(lines) != 4 {
			t.Fatalf("raw %v: %d lines", raw, len(lines))
		}
		want := [][]string{nil, {LabelMarker}, {LabelClient}, {LabelOutsideGateway}}
		gateways := []string{"gw.example.net", "gw.example.net", "gw.example.net", ""}
		for i, l := range lines {
			if !slices.Equal(l.Cortex.Labels, want[i]) || l.Cortex.Gateway != gateways[i] {
				t.Errorf("raw %v, line %d: labels %v gateway %q, want %v %q", raw, i, l.Cortex.Labels, l.Cortex.Gateway, want[i], gateways[i])
			}
		}
		wantSessions := map[string][]string{sessA: {LabelMarker}, sessB: {LabelClient}, sessC: {LabelOutsideGateway}}
		if !st.GatewayCheck || len(st.LabelledSessions) != 3 {
			t.Errorf("raw %v: stats %+v", raw, st)
		}
		for id, w := range wantSessions {
			if !slices.Equal(st.LabelledSessions[id], w) {
				t.Errorf("raw %v: session %s labels %v, want %v", raw, id, st.LabelledSessions[id], w)
			}
		}
		if !raw && strings.Contains(strings.ToLower(out.String()), "globex holdings") {
			t.Errorf("the client's name was not redacted: %s", out.String())
		}
	}
}

// With no lists the export labels nothing and says the gateway check is off.
func TestWrite_NoListsLabelNothing(t *testing.T) {
	a := withArchive(t, func(s *session.Store) {
		callAt(s, sessA, "a1", "api.elsewhere.example", `{"messages":[{"role":"user","content":"Example Confidential"}]}`, `{"content":[]}`)
	})
	var out bytes.Buffer
	st, err := Write(a, &out, Filter{Sessions: []string{sessA}, Identity: testConfig(t)})
	if err != nil {
		t.Fatal(err)
	}
	if st.GatewayCheck || st.LabelledSessions != nil || strings.Contains(out.String(), `"labels"`) || strings.Contains(out.String(), `"gateway"`) {
		t.Errorf("labelled with no lists: %+v: %s", st, out.String())
	}
}

// A label list that exists but cannot be read stops the export before a line is written, as a
// redact list does.
func TestWrite_UnreadableLabelListStops(t *testing.T) {
	dir := writeLists(t, map[string]string{markersFile: "Example\xff Confidential\n"})
	a := withArchive(t, func(s *session.Store) { callAt(s, sessA, "a1", "h", `{}`, `{}`) })
	var out bytes.Buffer
	cfg := testConfig(t)
	cfg.ListDir = dir
	_, err := Write(a, &out, Filter{Sessions: []string{sessA}, Raw: true, Identity: cfg})
	if !errors.Is(err, ErrListFile) || out.Len() > 0 {
		t.Errorf("err %v, wrote %d bytes", err, out.Len())
	}
}
