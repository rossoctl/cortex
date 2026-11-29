package contentexport

import (
	"os"
	"testing"
)

// redactEnv are the variables that add to the redact lists. The tests clear them, so none reads
// the entries of the machine that runs them.
var redactEnv = []string{"CORTEX_REDACT_NAMES", "CORTEX_REDACT_HOSTS"}

func TestMain(m *testing.M) {
	for _, v := range redactEnv {
		_ = os.Unsetenv(v)
	}
	os.Exit(m.Run())
}
