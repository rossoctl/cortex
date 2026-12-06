package contentexport

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var queryThreadCycleTime = windows.NewLazySystemDLL("kernel32.dll").NewProc("QueryThreadCycleTime")

// threadWork is the CPU cycles the calling thread has used, as content's test helper of the same
// name reads them: time spent waiting for a CPU does not count. The caller holds its thread.
func threadWork() int64 {
	var cycles uint64
	if r, _, _ := queryThreadCycleTime.Call(uintptr(windows.CurrentThread()), uintptr(unsafe.Pointer(&cycles))); r == 0 {
		return wallWork()
	}
	return int64(cycles)
}
