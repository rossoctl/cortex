//go:build !windows

package fsutil

import "os"

// Rename is os.Rename: outside Windows a rename over an open file succeeds.
func Rename(from, to string) error { return os.Rename(from, to) }

// Open is os.Open: outside Windows a rename never blocks an open.
func Open(name string) (*os.File, error) { return os.Open(name) } //nolint:gosec // the caller's path
