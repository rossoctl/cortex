//go:build linux || darwin || freebsd

package contentexport

import "golang.org/x/sys/unix"

// threadWork is the CPU time the calling thread has used, in nanoseconds, as content's test
// helper of the same name reads it. The caller holds its thread.
func threadWork() int64 {
	var ts unix.Timespec
	if unix.ClockGettime(unix.CLOCK_THREAD_CPUTIME_ID, &ts) != nil {
		return wallWork()
	}
	return ts.Nano()
}
