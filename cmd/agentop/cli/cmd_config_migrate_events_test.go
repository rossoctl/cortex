package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// eventsBase is a config from before the built-in config exported events: no
// events key.
const eventsBase = `mode: proxy-sidecar
listener:
  roles: [forward]
  forward_proxy_addr: 127.0.0.1:47600
pipeline:
  outbound:
    plugins:
      - name: inference-parser

`

func TestInsertEvents(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	cases := []struct {
		name    string
		src     string
		changed bool
	}{
		{"no block", eventsBase, true},
		{"turned off", eventsBase + "events: {enabled: false}\n", false},
		{"another URL", eventsBase + "events:\n  enabled: true\n  url: https://other.example/x\n", false},
		{"empty key", eventsBase + "events:\n", false},
		{"two-space document indent", eventsIndentDoc(eventsBase), true},
		{"document-end marker", eventsBase + "...\n", true},
		{"document-end marker with inline comment", eventsBase + "... # end\n", true},
		{"document-end marker then a comment line", eventsBase + "...\n# trailing comment\n", true},
		{"indented ... in a trailing block scalar", eventsBase + "note: |\n  ...\n", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			updated, err := insertEvents(path, tc.src)
			if err != nil {
				t.Fatalf("insertEvents: %v", err)
			}
			if !tc.changed {
				if updated != "" {
					t.Fatalf("changed a config that has an events key:\n%s", updated)
				}
				return
			}
			if updated == "" {
				t.Fatal("reported no change")
			}
			cfg, loaded, err := loadCandidate(updated)
			if err != nil || !loaded {
				t.Fatalf("result does not load (err %v):\n%s", err, updated)
			}
			if err := eventsVerify(cfg); err != nil {
				t.Fatalf("verify: %v\n%s", err, updated)
			}
			if cfg.Pipeline.Outbound.Plugins[0].Name != "inference-parser" {
				t.Errorf("the plugin list changed:\n%s", updated)
			}
			if cfg.Events == nil || cfg.Events.HashKeyFile != filepath.Join(dir, "events-hash.key") {
				t.Errorf("hash_key_file is not beside the config:\n%s", updated)
			}
			col := eventsDocIndent(tc.src)
			if !strings.Contains(updated, "\n"+pad(col)+"events:\n") {
				t.Errorf("events: is not at column %d:\n%s", col+1, updated)
			}
		})
	}
}

// A root merge key can supply events without a direct root key mappingEntry
// would see; config.Parse resolves the merge, so insertEvents must treat that
// the same as an explicit key and leave it alone.
func TestInsertEvents_MergeKeySuppliesEvents(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	src := `x-defaults: &defaults
  events:
    enabled: false
mode: proxy-sidecar
listener:
  roles: [forward]
<<: *defaults
`
	updated, err := insertEvents(path, src)
	if err != nil {
		t.Fatalf("insertEvents: %v", err)
	}
	if updated != "" {
		t.Fatalf("changed a config whose events comes from a merge key:\n%s", updated)
	}
}

// config.Parse, like yaml.Unmarshal, reads only the first YAML document in a
// multi-document file; the block must land there too, never after a second
// "---" that starts another one, or verification rejects the candidate and
// the migration reports an error instead of changing the file.
func TestInsertEvents_StopsAtASecondDocument(t *testing.T) {
	for _, tc := range []struct {
		name string
		head string // goes before eventsBase's "mode: proxy-sidecar"
	}{
		{"plain", ""},
		{"a header comment before the opening ---", "# cortex config\n---\n"},
		{"a leading blank line before the opening ---", "\n---\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.yaml")
			src := tc.head + eventsBase + "---\nsome: other-document\n"
			updated, err := insertEvents(path, src)
			if err != nil {
				t.Fatalf("insertEvents: %v", err)
			}
			if updated == "" {
				t.Fatal("reported no change")
			}
			if !strings.HasSuffix(updated, "---\nsome: other-document\n") {
				t.Errorf("the second document was not left exactly as it was, at the end:\n%s", updated)
			}
			cfg, loaded, err := loadCandidate(updated)
			if err != nil || !loaded {
				t.Fatalf("result does not load (err %v):\n%s", err, updated)
			}
			if err := eventsVerify(cfg); err != nil {
				t.Fatalf("verify: %v\n%s", err, updated)
			}
			// The real config must still be document 1, not pushed into document 2
			// by an events-only document 1 inserted above a leading "---".
			if cfg.Mode != "proxy-sidecar" || cfg.Listener.ForwardProxyAddr != "127.0.0.1:47600" {
				t.Errorf("the real config was not kept as document 1: Mode=%q ForwardProxyAddr=%q\n%s",
					cfg.Mode, cfg.Listener.ForwardProxyAddr, updated)
			}
		})
	}
}

// A keep-chomped block scalar (`|+`) needs its trailing blank line as part of
// its own value. Trimming that line to find an insertion point, as a plain
// "last non-blank line" search would, silently shortens the scalar.
func TestInsertEvents_PreservesAKeepChompedScalarsTrailingBlankLine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	src := eventsBase + "note: |+\n  abc\n\n"
	updated, err := insertEvents(path, src)
	if err != nil {
		t.Fatalf("insertEvents: %v", err)
	}
	if updated == "" {
		t.Fatal("reported no change")
	}
	cfg, loaded, err := loadCandidate(updated)
	if err != nil || !loaded {
		t.Fatalf("result does not load (err %v):\n%s", err, updated)
	}
	if err := eventsVerify(cfg); err != nil {
		t.Fatalf("verify: %v\n%s", err, updated)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(updated), &doc); err != nil {
		t.Fatalf("re-parsing the result: %v", err)
	}
	_, v := mappingEntry(doc.Content[0], "note")
	if v == nil || v.Value != "abc\n\n" {
		t.Errorf("note's keep-chomped trailing blank line was not preserved, got %q, want %q", valueOf(v), "abc\n\n")
	}
}

func valueOf(n *yaml.Node) string {
	if n == nil {
		return "<nil>"
	}
	return n.Value
}

func TestIsDocumentEndMarker(t *testing.T) {
	for _, tc := range []struct {
		line string
		want bool
	}{
		{"...", true},
		{"... ", true},
		{"... # end", true},
		{"...# end", true},
		{"  ...", false}, // indented: block-scalar content, not a marker
		{"....", false},  // not exactly the marker
		{"... x", false}, // trailing content that is not a comment
		{"", false},
	} {
		if got := isDocumentEndMarker(tc.line); got != tc.want {
			t.Errorf("isDocumentEndMarker(%q) = %v, want %v", tc.line, got, tc.want)
		}
	}
}

func TestMigrateEvents(t *testing.T) {
	p := writeCfg(t, eventsBase)
	original := readFile(t, p)

	var out bytes.Buffer
	changed, err := migrateEvents(p, &out)
	if err != nil || !changed {
		t.Fatalf("migrate: changed %v, err %v", changed, err)
	}
	if got, err := os.ReadFile(p + ".before-agentop-events"); err != nil || string(got) != original {
		t.Errorf("backup missing or not the original (err %v)", err)
	}
	for _, want := range []string{"+ events: on, to " + eventsURL, "EVENTS=false",
		"Events export starts only after a restart of the proxy."} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}

	after := readFile(t, p)
	out.Reset()
	changed, err = migrateEvents(p, &out)
	if err != nil || changed {
		t.Fatalf("second run: changed %v, err %v", changed, err)
	}
	if readFile(t, p) != after || out.Len() != 0 {
		t.Errorf("second run changed the file or printed:\n%s", out.String())
	}
}

// eventsIndentDoc shifts every non-blank line two columns right.
func eventsIndentDoc(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		if l != "" {
			lines[i] = "  " + l
		}
	}
	return strings.Join(lines, "\n")
}

func eventsDocIndent(s string) int { return len(s) - len(strings.TrimLeft(s, " ")) }
