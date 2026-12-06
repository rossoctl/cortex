package contentexport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
)

// Each line records the host its call went to, as recorded and unredacted (in a redacted export
// too, a host under an internal domain included), with its control characters replaced, so a
// receiver can check it against its own gateways; no gateway check labels it. A call with no host, and an
// imported call whatever its event says, carry no host key at all.
func TestWrite_HostIsRecordedNotJudged(t *testing.T) {
	dir := writeLists(t, map[string]string{"redact-hosts.txt": "corp.example\n"})
	a := withArchive(t, func(s *session.Store) {
		callAt(s, sessA, "a1", "proxy.corp.example:8443", `{"messages":[]}`, `{"content":[]}`)
		callAt(s, sessA, "a2", "api.elsewhere.example", `{"messages":[]}`, `{"content":[]}`)
		callAt(s, sessA, "a3", "", `{"messages":[]}`, `{"content":[]}`)
		callAt(s, sessA, "a4", "x\x1b[2Jy.example", `{"messages":[]}`, `{"content":[]}`)
		inf := &pipeline.InferenceExtension{Model: "claude-x"}
		src := model.ImportedSource("claude-code")
		s.AppendCapture(sessA, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest, RequestID: "i1",
			HTTPPath: "/v1/messages", Host: "imported.example", Inference: inf, Source: src}, &pipeline.RequestCapture{Forwarded: []byte(`{}`)})
	})
	for _, raw := range []bool{false, true} {
		var out bytes.Buffer
		cfg := testConfig(t)
		cfg.ListDir = dir
		if _, err := Write(a, &out, Filter{Sessions: []string{sessA}, Raw: raw, Identity: cfg}); err != nil {
			t.Fatal(err)
		}
		var hosts []string
		var keys []bool
		for _, ln := range bytes.Split(bytes.TrimSpace(out.Bytes()), []byte("\n")) {
			var l struct {
				Cortex map[string]json.RawMessage `json:"cortex"`
			}
			if err := json.Unmarshal(ln, &l); err != nil {
				t.Fatal(err)
			}
			h, ok := l.Cortex["host"]
			var s string
			_ = json.Unmarshal(h, &s)
			hosts, keys = append(hosts, s), append(keys, ok)
			if _, ok := l.Cortex["labels"]; ok && !bytes.Contains(ln, []byte(LabelImported)) {
				t.Errorf("raw %v: a line labelled for its host: %s", raw, ln)
			}
		}
		if len(hosts) != 5 || hosts[0] != "proxy.corp.example:8443" || hosts[1] != "api.elsewhere.example" ||
			keys[2] || strings.ContainsRune(hosts[3], '\x1b') || !strings.HasSuffix(hosts[3], "y.example") || keys[4] {
			t.Errorf("raw %v: hosts %q, present %v", raw, hosts, keys)
		}
	}
}

// cortex.host is not redacted, so a client's name in it labels the line, whether or not the body
// names the client, in a redacted export and a raw one, and Scan says so too; an imported call's
// host labels nothing, since it records none (from the review of #2405).
func TestWrite_AHostNamingAClientLabelsItsLine(t *testing.T) {
	dir := writeLists(t, map[string]string{clientsFile: "Acme\n"})
	a := withArchive(t, func(s *session.Store) {
		callAt(s, sessA, "a1", "acme-prod.openai.azure.com", `{"messages":[]}`, `{"content":[]}`)
		callAt(s, sessB, "b1", "api.elsewhere.example", `{"messages":[]}`, `{"content":[]}`)
		inf := &pipeline.InferenceExtension{Model: "claude-x"}
		s.AppendCapture(sessC, pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest, RequestID: "c1",
			HTTPPath: "/v1/messages", Host: "acme.example", Inference: inf, Source: model.ImportedSource("claude-code")},
			&pipeline.RequestCapture{Forwarded: []byte(`{}`)})
	})
	for _, raw := range []bool{false, true} {
		var out bytes.Buffer
		cfg := testConfig(t)
		cfg.ListDir = dir
		if _, err := Write(a, &out, Filter{Sessions: []string{sessA, sessB, sessC}, Raw: raw, Identity: cfg}); err != nil {
			t.Fatal(err)
		}
		lines := exportLines(t, out.Bytes())
		want := [][]string{{LabelClient}, nil, {LabelImported}}
		if len(lines) != 3 {
			t.Fatalf("raw %v: %d lines", raw, len(lines))
		}
		for i, l := range lines {
			if !slices.Equal(l.Cortex.Labels, want[i]) {
				t.Errorf("raw %v, line %d (%q): labels %v, want %v", raw, i, l.Cortex.Host, l.Cortex.Labels, want[i])
			}
		}
	}
	cfg := testConfig(t)
	cfg.ListDir = dir
	res, err := Scan(context.Background(), a, Filter{Identity: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Sessions[sessA].Labels; !slices.Equal(got, []string{LabelClient}) {
		t.Errorf("Scan: %s labels %v", sessA, got)
	}
	if got := res.Sessions[sessB].Labels; got != nil {
		t.Errorf("Scan: %s labels %v", sessB, got)
	}
	if got := res.Sessions[sessC].Labels; !slices.Equal(got, []string{LabelImported}) {
		t.Errorf("Scan: %s labels %v", sessC, got)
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

// A match that runs into a longer word ("Example" and "Confidentiality", far apart) costs at most
// one try per listed phrase that is a word-prefix of another, however much space stands between
// its words: the work is counted, not timed. Trying the match's every shorter end was 50,000 tries
// for 50,000 spaces, each reading the span again; trying every phrase made 300 clients sharing a
// first word 300 passes (from the reviews of #2405). The shorter phrase is still found.
func TestLabels_ALongMatchCostsOneTryPerPrefixPhrase(t *testing.T) {
	tries := 0
	onPhraseTried = func() { tries++ }
	t.Cleanup(func() { onPhraseTried = nil })
	count := func(m *phraseMatcher, s string, want int, wantMatch bool) {
		t.Helper()
		tries = 0
		if m.has(s) != wantMatch {
			t.Errorf("%.30q...: matched %v, want %v", s, !wantMatch, wantMatch)
		}
		if tries != want {
			// Fatal: at 50,000 separators, a try per end would take minutes.
			t.Fatalf("%.30q... (%d bytes): %d tries, want %d", s, len(s), tries, want)
		}
	}
	// No phrase is a prefix of another: no try. Any separator: spaces, a line break escaped in
	// JSON, &nbsp; (clawgenti's probes).
	m := newPhraseMatcher([]string{"Example Confidential", "Globex Holdings"}, "test")
	for _, sep := range []string{" ", `\n`, "&nbsp;"} {
		for _, n := range []int{10, 50_000} {
			count(m, "Example"+strings.Repeat(sep, n)+"Confidentiality", 0, false)
		}
	}
	// 300 clients sharing a first word: "Acme Foo1" is no word-prefix of "Acme Foo10".
	var clients []string
	for i := range 300 {
		clients = append(clients, fmt.Sprintf("Acme Foo%d", i))
	}
	m = newPhraseMatcher(clients, "test")
	for _, n := range []int{10, 50_000} {
		count(m, "Acme"+strings.Repeat(" ", n)+"Foo1x", 0, false)
	}
	// "Acme" is a word-prefix of "Acme Inc": one try, and it is found when it ends a word.
	m = newPhraseMatcher([]string{"Acme", "Acme Inc"}, "test")
	for _, n := range []int{10, 50_000} {
		count(m, "xAcme"+strings.Repeat(" ", n)+"Incx", 1, false)
		count(m, "Acme"+strings.Repeat(" ", n)+"Incorporated", 1, true)
	}
}

// Which phrases can end inside a longer one's match, at a word's end.
func TestLabels_PrefixOfAnother(t *testing.T) {
	all := map[string][]string{}
	for _, p := range []string{"acme", "acme inc", "acme inc.", "foo1", "foo10", "hewlett", "hewlett-packard", "café", "cafés", "zed"} {
		all[p] = strings.Fields(p)
	}
	for p, want := range map[string]bool{
		"acme": true, "acme inc": true, "acme inc.": false, "foo1": false, "foo10": false,
		"hewlett": true, "hewlett-packard": false, "café": false, "cafés": false, "zed": false,
	} {
		if got := prefixOfAnother(all[p], all); got != want {
			t.Errorf("%q: %v, want %v", p, got, want)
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

// Each line carries the labels its call earns, and its host; the stats give each labelled
// session's labels. A marking in the response and a client's name that the terms list also
// redacts each label their line, in a redacted export and in a raw one; a clean call is not
// labelled, wherever it went. The label never carries the match.
func TestWrite_Labels(t *testing.T) {
	dir := writeLists(t, map[string]string{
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
		want := [][]string{nil, {LabelMarker}, {LabelClient}, nil}
		hosts := []string{"eu.gw.example.net:443", "gw.example.net", "gw.example.net", "api.elsewhere.example"}
		for i, l := range lines {
			if !slices.Equal(l.Cortex.Labels, want[i]) || l.Cortex.Host != hosts[i] {
				t.Errorf("raw %v, line %d: labels %v host %q, want %v %q", raw, i, l.Cortex.Labels, l.Cortex.Host, want[i], hosts[i])
			}
		}
		wantSessions := map[string][]string{sessA: {LabelMarker}, sessB: {LabelClient}}
		if !st.MarkerCheck || !st.ClientCheck || len(st.LabelledSessions) != 2 {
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

// With no lists the export labels nothing and says the checks are off; no line names a gateway.
func TestWrite_NoListsLabelNothing(t *testing.T) {
	a := withArchive(t, func(s *session.Store) {
		callAt(s, sessA, "a1", "api.elsewhere.example", `{"messages":[{"role":"user","content":"Example Confidential"}]}`, `{"content":[]}`)
	})
	var out bytes.Buffer
	st, err := Write(a, &out, Filter{Sessions: []string{sessA}, Identity: testConfig(t)})
	if err != nil {
		t.Fatal(err)
	}
	if st.MarkerCheck || st.ClientCheck || st.LabelledSessions != nil || strings.Contains(out.String(), `"labels"`) || strings.Contains(out.String(), `"gateway"`) {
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
