package cli

import (
	"bytes"
	"strings"
	"testing"
)

// The command refuses what it cannot serve before it asks the proxy anything: no session, a
// stray argument, a .gz file without --gzip, --gzip without --out.
func TestExportContent_Usage(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"no session":      {nil, "--session"},
		"stray argument":  {[]string{"--session", "s1", "out.jsonl"}, "unexpected argument"},
		"gz without flag": {[]string{"--session", "s1", "--out", "x.gz"}, "add --gzip"},
		"gzip to stdout":  {[]string{"--session", "s1", "--gzip"}, "--gzip writes a file"},
		"force to stdout": {[]string{"--session", "s1", "--force"}, "--force is for --out"},
	} {
		var stdout, stderr bytes.Buffer
		if code := runExportContent(tc.args, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), tc.want) {
			t.Errorf("%s: exit %d, stderr %q; want 2 and %q", name, code, stderr.String(), tc.want)
		}
	}
}
