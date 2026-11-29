//go:build !windows

package claude

import "os"

// replaceFile is os.Rename(tmp, path): elsewhere a rename over an open file succeeds.
func replaceFile(tmp, path string) error { return os.Rename(tmp, path) }
