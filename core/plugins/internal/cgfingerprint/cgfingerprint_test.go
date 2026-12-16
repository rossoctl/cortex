package cgfingerprint

import (
	"testing"

	"github.com/rossoctl/context-guru/accwire"
)

func TestApplyFollowsTheEnvironment(t *testing.T) {
	t.Cleanup(func() { accwire.SetFingerprints(false) })
	for _, tc := range []struct {
		env  string
		want bool
	}{{"", true}, {"on", true}, {"1", true}, {"off", false}} {
		t.Setenv(EnvVar, tc.env)
		accwire.SetFingerprints(!tc.want) // start from the other value, so Apply must set it
		Apply()
		if got := accwire.FingerprintsOn(); got != tc.want {
			t.Errorf("%s=%q: fingerprints on = %v, want %v", EnvVar, tc.env, got, tc.want)
		}
	}
}
