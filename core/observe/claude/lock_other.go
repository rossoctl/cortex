//go:build !unix && !windows

package claude

// lockMetadata is a no-op where neither flock (lock_unix.go) nor LockFileEx (lock_windows.go) is
// available: plan9, wasm. A no-op leaves those platforms where every platform was before the lock
// existed: the recovery pass below the save, and best-effort merge semantics.
func lockMetadata(string) (func(), error) {
	return func() {}, nil
}
