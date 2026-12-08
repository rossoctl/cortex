//go:build linux || darwin || freebsd

package content

import "golang.org/x/sys/unix"

// threadWork is the CPU time the calling thread has used, in nanoseconds: time it spent waiting
// for a CPU, which a loaded machine adds to the wall clock, does not count. The caller holds its
// thread (runtime.LockOSThread) between two readings.
func threadWork() int64 {
	var ts unix.Timespec
	if unix.ClockGettime(unix.CLOCK_THREAD_CPUTIME_ID, &ts) != nil {
		return wallWork()
	}
	return ts.Nano()
}
