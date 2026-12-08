//go:build !linux && !darwin && !freebsd && !windows

package contentexport

// threadWork falls back to the wall clock where no per-thread CPU clock is read.
func threadWork() int64 { return wallWork() }
