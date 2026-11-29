//go:build !windows

package claude

import "os"

// replaceFile is os.Rename(tmp, path): elsewhere a rename over an open file succeeds.
func replaceFile(tmp, path string) error { return os.Rename(tmp, path) }

// openMetadata is os.Open: elsewhere a rename does not block a reader.
func openMetadata(path string) (*os.File, error) { return os.Open(path) } //nolint:gosec // operator-supplied path
