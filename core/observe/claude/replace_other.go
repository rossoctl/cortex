//go:build !windows

package claude

import "os"

// replaceFile is os.Rename(tmp, path): elsewhere a rename over an open file succeeds.
func replaceFile(tmp, path string) error { return os.Rename(tmp, path) }

// OpenMetadata is os.Open: elsewhere a rename does not block a reader. See replace_windows.go.
func OpenMetadata(path string) (*os.File, error) { return os.Open(path) } //nolint:gosec // operator-supplied path
