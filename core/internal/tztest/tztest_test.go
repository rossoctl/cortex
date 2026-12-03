package tztest

import (
	"archive/zip"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestMain points ZONEINFO, which time.LoadLocation reads first, at a database whose
// America/New_York is always -04, the way a runner with a newer tz release disagreed with the
// fixtures on CI. time reads ZONEINFO once per process, at the first LoadLocation, so it is set
// here before any test and the database lives until the last one (go test -count=N included).
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "tztest-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := writeDatabase(filepath.Join(dir, "zoneinfo.zip"), map[string]string{"America/New_York": "Etc/GMT+4"}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Setenv("ZONEINFO", filepath.Join(dir, "zoneinfo.zip"))
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// A zone comes from the pinned release whatever the machine's database says. The test first
// checks time.LoadLocation does follow ZONEINFO here (or it proves nothing), then that Load
// does not.
func TestLoad_IgnoresTheHostsDatabase(t *testing.T) {
	january := func(loc *time.Location) int {
		_, off := time.Date(2020, 1, 15, 12, 0, 0, 0, loc).Zone()
		return off
	}
	host, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	if got := january(host); got != -4*3600 {
		t.Fatalf("time.LoadLocation did not read ZONEINFO (offset %d): this test checks nothing here", got)
	}
	loc := Load(t, "America/New_York")
	if got := january(loc); got != -5*3600 {
		t.Errorf("Load followed ZONEINFO: America/New_York in January 2020 is %d, want -18000", got)
	}
	if loc.String() != "America/New_York" {
		t.Errorf("zone name %q", loc.String())
	}
	if Load(t, "UTC") != time.UTC {
		t.Error(`Load("UTC") is not time.UTC`)
	}
}

// The DST fixtures rest on the pinned release's Havana falling back on 2026-11-01. tzdata 2026f
// dropped that; a refresh of zones/ to it must fail here, by name, before it fails them.
func TestRelease_HavanaFallsBackOn20261101(t *testing.T) {
	havana := Load(t, "America/Havana")
	for _, c := range []struct {
		at   time.Time
		want int
	}{
		{time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC), -4 * 3600},
		{time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC), -5 * 3600},
	} {
		if _, off := c.at.In(havana).Zone(); off != c.want {
			t.Errorf("America/Havana at %s: offset %d, want %d (tzdata %s)", c.at.Format(time.DateOnly), off, c.want, Release)
		}
	}
}

// Every file in zones/ is a zone time can read.
func TestZones_AllLoad(t *testing.T) {
	n := 0
	err := fs.WalkDir(zones, "zones", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		name := path[len("zones/"):]
		if Load(t, name).String() != name {
			t.Errorf("zone %q loads under another name", name)
		}
		n++
		return nil
	})
	if err != nil || n == 0 {
		t.Fatalf("walking zones/: %d files, %v", n, err)
	}
}

// writeDatabase writes a zone database to path with each zone in swap given another embedded
// zone's data. Entries are stored, not compressed: time's zip reader reads only those.
func writeDatabase(path string, swap map[string]string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	w := zip.NewWriter(f)
	for name, from := range swap {
		data, err := zones.ReadFile("zones/" + from)
		if err != nil {
			return err
		}
		e, err := w.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
		if err != nil {
			return err
		}
		if _, err := e.Write(data); err != nil {
			return err
		}
	}
	return w.Close()
}
