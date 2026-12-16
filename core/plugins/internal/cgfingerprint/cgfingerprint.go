// Package cgfingerprint turns on the change fingerprints (accountant#200, Option B) for the plugins that
// build accountant operations: context-guru and tool-prune.
//
// The switch is context-guru's own (accwire.SetFingerprints). It is off in the library and on in a host.
// The context-guru proxy turns it on at start and reads CG_FINGERPRINTS=off as the way out. This package
// does the same, so one env var gives one answer in both hosts.
package cgfingerprint

import (
	"os"

	"github.com/rossoctl/context-guru/accwire"
)

// EnvVar is the way out: CG_FINGERPRINTS=off turns the fingerprints off, and the accountant then keeps
// its size rules. It is the same name and the same value as the context-guru proxy's.
const EnvVar = "CG_FINGERPRINTS"

// Apply sets the process switch from the environment: on, unless CG_FINGERPRINTS is "off". A plugin calls it
// when it starts. It is safe to call again: it sets the same value each time.
func Apply() { accwire.SetFingerprints(Enabled()) }

// Enabled says what Apply sets.
func Enabled() bool { return os.Getenv(EnvVar) != "off" }
