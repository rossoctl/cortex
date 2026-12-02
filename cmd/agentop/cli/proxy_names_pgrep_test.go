package cli

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The docs hand users the same pgrep pattern the remedies print. They are three
// separate strings in two languages, so a change to one is exactly the kind of thing
// that reaches the others late or never — which matters here because the WRONG pattern
// is not merely unhelpful: `pgrep -x cortex` now matches the user's own viewer, and
// docs/troubleshooting.md pipes it into `kill`.
var pgrepDocs = []string{
	"docs/troubleshooting.md",
	"docs/laptop-service.md",
}

func TestDocsUseTheProxyPgrepPattern(t *testing.T) {
	for _, doc := range pgrepDocs {
		b, err := os.ReadFile(filepath.Join("..", "..", "..", doc))
		if err != nil {
			t.Fatalf("reading %s: %v", doc, err)
		}
		body := string(b)
		if !strings.Contains(body, pgrepProxyPattern) {
			t.Errorf("%s does not use pgrepProxyPattern (%s)\n\n"+
				"  The remedies in cmd_service.go print that pattern; a doc with a different\n"+
				"  one sends the user after a different set of processes.", doc, pgrepProxyPattern)
		}
		// And specifically not the pattern this replaced, which also matches every
		// `cortex agentop <sub>` process.
		if regexp.MustCompile(`pgrep -l?x cortex`).MatchString(body) {
			t.Errorf("%s still says `pgrep -x cortex`, which now also matches an agentop "+
				"command: the shim execs `cortex agentop <sub>`, so that pattern lists — and in "+
				"troubleshooting.md kills — the user's own viewer", doc)
		}
	}
}

// TestPgrepPatternSeparatesProxiesFromCommands is the pattern's whole job, checked
// against the command lines both halves actually produce.
func TestPgrepPatternSeparatesProxiesFromCommands(t *testing.T) {
	re := regexp.MustCompile(strings.Trim(pgrepProxyPattern, "'"))
	for _, tc := range []struct {
		cmdline string
		want    bool
	}{
		{"/u/.local/bin/cortex --config /u/.cortex/config.yaml", true},
		{"/u/.local/bin/cortex --supervise --config /u/.cortex/config.yaml", true},
		{"/u/.local/bin/cortex --local", true},
		{"/u/.local/bin/cortex agentop observe", false},
		{"/u/.local/bin/cortex agentop exec -- claude", false},
		{"/u/.local/bin/cortex agentop service status", false},
	} {
		if got := re.MatchString(tc.cmdline); got != tc.want {
			t.Errorf("match(%q) = %v, want %v", tc.cmdline, got, tc.want)
		}
	}
}
