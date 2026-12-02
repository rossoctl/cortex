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
// against the command lines both halves actually produce — AND against command lines
// that merely contain the word.
//
// The second group is the one that matters. The first version of this test had only
// the six `cortex …` cases, so it proved the proxy/agentop distinction and nothing
// about the much larger surface the pattern had opened: with no start anchor it also
// matched `tmux new -s cortex`, `nvim ~/src/cortex` and `/usr/bin/notcortex --config`,
// and docs/troubleshooting.md pipes this pattern into `kill`. Testing the distinction
// being fixed, rather than the thing being matched, is how that shipped.
func TestPgrepPatternSeparatesProxiesFromCommands(t *testing.T) {
	re := regexp.MustCompile(strings.Trim(pgrepProxyPattern, "'"))
	for _, tc := range []struct {
		cmdline string
		want    bool
		why     string
	}{
		// The proxy, in every shape it is started in.
		{"/u/.local/bin/cortex --config /u/.cortex/config.yaml", true, "service"},
		{"/u/.local/bin/cortex --supervise --config /u/.cortex/config.yaml", true, "supervisor"},
		{"/u/.local/bin/cortex --local", true, "by hand"},
		{"cortex --local", true, "by hand, on PATH"},
		{"./bin/cortex --local", true, "from a build tree"},

		// The agentop commands, which run as `cortex agentop <sub>` since the merge.
		{"/u/.local/bin/cortex agentop observe", false, "the viewer"},
		{"/u/.local/bin/cortex agentop exec -- claude", false, "an exec session"},
		{"/u/.local/bin/cortex agentop service status", false, "a service query"},

		// Anything that merely mentions cortex. These are what the missing anchor
		// matched, and `kill` is what troubleshooting.md does with the result.
		{"tmux new -s cortex", false, "a tmux session named cortex"},
		{"nvim /home/u/src/rossoctl/cortex", false, "an editor on a checkout"},
		{"code /home/u/src/cortex", false, "an editor on a checkout"},
		{"tail -f /var/log/cortex", false, "a log tail"},
		{"/usr/bin/notcortex --config x", false, "a different program ending in cortex"},
	} {
		if got := re.MatchString(tc.cmdline); got != tc.want {
			t.Errorf("match(%q) = %v, want %v (%s)", tc.cmdline, got, tc.want, tc.why)
		}
	}
}
