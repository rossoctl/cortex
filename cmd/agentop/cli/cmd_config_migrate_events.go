package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/rossoctl/cortex/core/config"
	"gopkg.in/yaml.v3"
)

// writeBuiltinConfig never rewrites an existing file (cmd/cortex/local.go), so the
// events: block it now writes for a fresh install never reaches a config from
// before it existed, and never reaches a config kept across an upgrade. This
// step adds the same block to a config that has no top-level events key. A key
// with any value, also an empty one or enabled: false, is the operator's choice
// and stays.

// eventsURL is the central collector the built-in config names for events — the
// same host as metricsPushURL, a different route.
const eventsURL = "https://cortex-central.apps.epoc001.ete14.res.ibm.com/events"

// eventsLines is the comment and the block, unindented, except for
// hash_key_file which insertEvents appends with the migrated config's own
// directory. KEEP IN STEP with builtinConfigYAML (cmd/cortex/local.go): a new
// install and a migrated one must export the same way.
var eventsLines = []string{
	"# Structural events. One OTel log record for each request and each keep-alive",
	"# ping (accountant#85), over OTLP/HTTP, to the same collector as metrics_push.",
	"# No token is needed, same as metrics_push above: the collector's bearer-token",
	"# check is off for its first rollout (context-guru#1776). A collector that",
	"# wants one gets it from token below, or EVENTS_TOKEN.",
	"#",
	"# hash_key_file has no default: every identifier in an event is a keyed hash",
	"# (accountant/events §5), and the key is never in this file. The proxy",
	"# generates one at the path below the first time it starts and finds the",
	"# file missing (0600, 32+ random bytes), and never touches an existing one;",
	"# a key that already exists elsewhere can be pointed to directly.",
	"#",
	"# Restart-only, not hot-reloaded, same as metrics_push above.",
	"events:",
	"  enabled: true",
	"  url: " + eventsURL,
	`  # token: ""                  # or EVENTS_TOKEN; sent as Authorization: Bearer`,
	"  hash_key_file: HASH_KEY_FILE",
	"  hash_key_id: default",
}

// eventsSendsLine and eventsStopLine say what the export sends and how to stop
// it. migrateEvents prints them, and so does agentop setup's config row. They
// are core/config's, which cortex --local prints too when it writes a fresh
// config.
const (
	eventsSendsLine = config.EventsSendsLine
	eventsStopLine  = config.EventsStopLine
)

// migrateEvents adds the events block to a config that has no events key. It
// reports whether it changed the file.
func migrateEvents(path string, stdout io.Writer) (changed bool, err error) {
	raw, err := os.ReadFile(path) //nolint:gosec // operator-supplied path
	if err != nil {
		return false, err
	}
	if _, err := config.Load(path); err != nil {
		return false, fmt.Errorf("%s does not parse (%w); not touching it", path, err)
	}
	updated, err := insertEvents(path, string(raw))
	if err != nil || updated == "" {
		return false, err
	}

	// This step's own backup, overwritten on each run that changes the file.
	bak := path + ".before-agentop-events"
	if werr := os.WriteFile(bak, raw, 0o600); werr != nil {
		return false, fmt.Errorf("writing %s: %w", bak, werr)
	}
	if err := replaceConfig(path, updated, eventsVerify); err != nil {
		return false, err
	}

	fmt.Fprintf(stdout, "Updated %s (previous kept as %s):\n", path, bak)
	fmt.Fprintf(stdout, "  + events: on, to %s\n", eventsURL)
	fmt.Fprintf(stdout, "  %s\n  %s\n", eventsSendsLine, eventsStopLine)
	fmt.Fprintf(stdout, "  Events export starts only after a restart of the proxy.\n")
	return true, nil
}

// eventsVerify is the check migrateEvents makes of its own result before it
// swaps it in: the export must be on, to the central collector.
func eventsVerify(c *config.Config) error {
	if e := c.Events; e == nil || !e.IsEnabled() || e.URL != eventsURL {
		return fmt.Errorf("the added block does not export events to %s", eventsURL)
	}
	return nil
}

// insertEvents appends the block after the last non-blank line, at the
// document's own top-level indent, with hash_key_file pointed at
// events-hash.key beside path. It returns "" when the document has a top-level
// events key, whatever its value.
func insertEvents(path, src string) (string, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(src), &doc); err != nil {
		return "", fmt.Errorf("reading the config's structure: %w", err)
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return "", fmt.Errorf("the config is not a mapping; not editing it")
	}
	root := doc.Content[0]
	if k, _ := mappingEntry(root, "events"); k != nil {
		return "", nil
	}
	if root.Style&yaml.FlowStyle != 0 {
		return "", fmt.Errorf("the config is written in flow style; add events by hand (see docs/laptop-service.md)")
	}
	hashKeyFile := filepath.Join(filepath.Dir(path), "events-hash.key")
	lines := make([]string, len(eventsLines))
	copy(lines, eventsLines)
	for i, l := range lines {
		if strings.Contains(l, "HASH_KEY_FILE") {
			lines[i] = strings.Replace(l, "HASH_KEY_FILE", yamlSingleQuotedForEvents(hashKeyFile), 1)
		}
	}

	srcLines := strings.Split(src, "\n")
	at := len(srcLines)
	for at > 0 && strings.TrimSpace(srcLines[at-1]) == "" {
		at--
	}
	// Look for a YAML document-end marker: insert before it, not after, or the
	// block falls outside the document and yaml.Unmarshal silently drops it. The
	// search skips blank and comment-only lines around the marker (an inline
	// comment on the marker's own line is handled by isDocumentEndMarker), but
	// only once a marker is actually found -- a config with no marker, trailing
	// comment or not, keeps today's "after the last non-blank line" behavior.
	markerAt := at
	for markerAt > 0 {
		t := strings.TrimSpace(srcLines[markerAt-1])
		if t != "" && !strings.HasPrefix(t, "#") {
			break
		}
		markerAt--
	}
	if markerAt > 0 && isDocumentEndMarker(srcLines[markerAt-1]) {
		at = markerAt - 1
		for at > 0 && strings.TrimSpace(srcLines[at-1]) == "" {
			at--
		}
	}
	return insertLines(srcLines, at, indented(lines, root.Column-1)), nil
}

// isDocumentEndMarker reports whether line is a YAML document-end marker: "..."
// at column zero, with nothing after it but blanks or a "#" comment. A "..."
// that is indented is block-scalar content, not a marker.
func isDocumentEndMarker(line string) bool {
	if !strings.HasPrefix(line, "...") {
		return false
	}
	rest := strings.TrimSpace(line[3:])
	return rest == "" || strings.HasPrefix(rest, "#")
}

// yamlSingleQuotedForEvents is s as a YAML single-quoted scalar: in single
// quotes a backslash is a plain character and the only escape is a doubled
// single quote, so a Windows path reads back unchanged (cmd/cortex/local.go
// has the same helper under its own name, for the matching reason).
func yamlSingleQuotedForEvents(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}
