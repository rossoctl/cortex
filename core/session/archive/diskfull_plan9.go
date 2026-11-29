//go:build plan9

package archive

// diskFull reports whether err is a full disk. Plan 9 has no errno for it, so the archive does
// not pause there.
func diskFull(error) bool { return false }
