// Package tztest loads real time zones for tests from a tz release pinned in this repository,
// never from the machine that runs them.
//
// PINNED HERE, NOT THE HOST'S, NOT THE TOOLCHAIN'S. time.LoadLocation reads the ZONEINFO file,
// then the host's zone files (/usr/share/zoneinfo and the like), and only then the copy that
// importing time/tzdata embeds. So a test that imports time/tzdata still follows whatever tz
// release the machine running it has. The DST tests pin dates measured against one release,
// and a runner with a newer one fails them: tzdata 2026f (Cuba keeps -04 from 2026-11-01 to
// 2027-11-07) broke the America/Havana 2026-11-01 cases on CI for a PR that changed no Go.
// The Go toolchain's own database would not pin it either: it is whatever Go runs the tests.
//
// So the zones the tests use are copied into zones/, from tzdata 2025c (Go 1.26.10's
// lib/time/zoneinfo.zip), the release the fixtures were measured against, and embedded. A
// test that needs another zone adds its file from the same release; a move to a newer
// release replaces them all and re-measures the fixtures.
package tztest

import (
	"embed"
	"testing"
	"time"
)

// Release is the tz release the files in zones/ come from.
const Release = "2025c"

//go:embed zones
var zones embed.FS

// Load returns the zone name from the pinned release. It FAILS the test, never skips it, when
// it cannot: a skip would report a pass for a test that never ran the code it covers. "UTC" is
// time.UTC, as time.LoadLocation returns it, so zones/ has no file for it.
func Load(t testing.TB, name string) *time.Location {
	t.Helper()
	if name == "UTC" {
		return time.UTC
	}
	data, err := zones.ReadFile("zones/" + name)
	if err != nil {
		t.Fatalf("tztest: zone %q is not in zones/ (tzdata %s): add its file from that release", name, Release)
	}
	loc, err := time.LoadLocationFromTZData(name, data)
	if err != nil {
		t.Fatalf("tztest: zone %q: %v", name, err)
	}
	return loc
}
