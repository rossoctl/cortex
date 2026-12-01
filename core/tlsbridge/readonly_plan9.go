//go:build plan9

package tlsbridge

// readOnlyFS reports whether err is a write refused because the file system is read-only. Plan 9
// has no errno for it.
func readOnlyFS(error) bool { return false }
