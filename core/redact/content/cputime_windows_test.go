package content

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var queryThreadCycleTime = windows.NewLazySystemDLL("kernel32.dll").NewProc("QueryThreadCycleTime")

// threadWork is the CPU cycles the calling thread has used: time it spent waiting for a CPU,
// which a loaded machine adds to the wall clock, does not count. Cycles, not nanoseconds, which
// is fine for a ratio. The caller holds its thread (runtime.LockOSThread) between two readings.
func threadWork() int64 {
	var cycles uint64
	if r, _, _ := queryThreadCycleTime.Call(uintptr(windows.CurrentThread()), uintptr(unsafe.Pointer(&cycles))); r == 0 {
		return wallWork()
	}
	return int64(cycles)
}
