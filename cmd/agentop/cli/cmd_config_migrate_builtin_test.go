package cli

import (
	"os"
	"strings"
	"testing"
)

// The context-guru and metrics push migrations write copies of blocks in
// builtinConfigYAML. agentop cannot import cmd/cortex, so this test reads its
// source: a new install and a migrated one must get the same blocks.
//
// metricsPushLines' "url: " line is skipped: both files build it from
// core/config.MetricsPushURL (core/config/central.yaml) rather than repeating a
// literal, so local.go's source has a Go expression there, not the URL text.
// That the two use the same value is covered elsewhere: metricsPushURL here is
// config.MetricsPushURL, and local.go's builtinMetricsPushURL is too.
func TestMigrationBlocksMatchTheBuiltinConfig(t *testing.T) {
	src, err := os.ReadFile("../../cortex/local.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "config.MetricsPushURL") {
		t.Error("cmd/cortex/local.go no longer builds builtinMetricsPushURL from config.MetricsPushURL")
	}
	if block := strings.Join(indented(contextGuruEntryLines, 6), "\n"); !strings.Contains(string(src), block) {
		t.Errorf("cmd/cortex/local.go does not contain the context-guru entry that the migration writes:\n%s", block)
	}
	for i, part := range splitAtURLLine(metricsPushLines) {
		if block := strings.Join(indented(part, 0), "\n"); !strings.Contains(string(src), block) {
			t.Errorf("cmd/cortex/local.go does not contain part %d of the metrics_push block that the migration writes:\n%s", i, block)
		}
	}
}

// splitAtURLLine splits lines around its "url: ..." line, leaving that line out
// of both parts: see this test's doc comment.
func splitAtURLLine(lines []string) [][]string {
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "url:") {
			return [][]string{lines[:i], lines[i+1:]}
		}
	}
	return [][]string{lines}
}
