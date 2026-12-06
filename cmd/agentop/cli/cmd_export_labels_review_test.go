package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/cmd/agentop/apiclient"
)

// From the reviews of b6f3a3d87: a session id with a control character (an import takes it from a
// transcript as written) is shown with U+FFFD, never sent to the terminal; and one labelled session
// is one session.
func TestPrintExportLabels_SanitizesIDsAndCountsOne(t *testing.T) {
	var out bytes.Buffer
	printExportLabels(&out, apiclient.ExportLabels{
		ClientCheck: true, GatewayCheck: true, MarkerCheck: true, Labelled: 1,
		Sessions: map[string][]string{"s\x1b[2Jx": {"client-name"}},
	})
	got := out.String()
	if strings.ContainsRune(got, '\x1b') {
		t.Errorf("an ESC reached the terminal: %q", got)
	}
	if !strings.Contains(got, "s�[2Jx") {
		t.Errorf("the id is not shown sanitized: %q", got)
	}
	if !strings.Contains(got, "  1 labelled session:\n") {
		t.Errorf("one session is not counted as one: %q", got)
	}
}
