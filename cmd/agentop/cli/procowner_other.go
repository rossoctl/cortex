//go:build !darwin && !linux

package cli

// procOwnedByMe cannot be answered here; execProxyOwned skips the check on such hosts,
// where peerproc's lookups are not implemented either.
func procOwnedByMe(int32) bool { return true }
