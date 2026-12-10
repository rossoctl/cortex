package main

import (
	"testing"

	"github.com/rossoctl/cortex/core/portable"
)

// TestPortableSessionAPIOptions_OnlyInPortableMode: only a portable proxy moves the content
// export's lists into its directory (#2474). An installed or in-cluster proxy gets no option,
// so it reads ~/.cortex as before.
func TestPortableSessionAPIOptions_OnlyInPortableMode(t *testing.T) {
	p := portable.PathsFor("/work/" + portable.DirName)
	if got := portableSessionAPIOptions(false, p); got != nil {
		t.Errorf("portable mode off: %d session API options, want none", len(got))
	}
	if got := portableSessionAPIOptions(true, portable.Paths{}); got != nil {
		t.Errorf("portable mode on with no directory: %d options, want none", len(got))
	}
	if got := portableSessionAPIOptions(true, p); len(got) != 1 {
		t.Errorf("portable mode on: %d options, want the export list directory", len(got))
	}
}
