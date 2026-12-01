package claude

import (
	"os"

	"github.com/rossoctl/cortex/core/fsutil"
)

// OpenMetadata opens a session metadata file for reading: os.Open, retried on Windows while a
// save is replacing the file. It shipped in v0.10.3, before the retry moved to core/fsutil, and
// is kept so callers of this package still build.
//
// Deprecated: use fsutil.Open.
func OpenMetadata(path string) (*os.File, error) { return fsutil.Open(path) }
