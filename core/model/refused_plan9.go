//go:build plan9

package model

// connRefused reports whether err is a connection the peer refused. Plan 9 has no errno for it,
// so a refused upstream is recorded as upstream_error there.
func connRefused(error) bool { return false }
