//go:build darwin

package peerproc

import (
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

// A sandbox that denies process-info-pidinfo for (target others) refuses proc_pidpath on
// every process but this one, and the self-test looks up only this one, so a refusal has
// to be recognised where a lookup fails (#2448). Only a failure on a live process of this
// user is a refusal: a process that exited is ESRCH, another user's process can be refused
// for its owner, and this process's own lookup says nothing about other processes.
func TestExeLookupRefused(t *testing.T) {
	me, other := int32(os.Getpid()), int32(os.Getpid()+1)
	uid := os.Getuid()
	for _, c := range []struct {
		name  string
		errno unix.Errno
		pid   int32
		uid   int
		want  bool
	}{
		{"a path was read", 0, other, uid, false},
		{"the process exited", unix.ESRCH, other, uid, false},
		{"another user's process", unix.EPERM, other, uid + 1, false},
		{"this process", unix.EPERM, me, uid, false},
		{"a sandbox refused it", unix.EPERM, other, uid, true},
		{"an errno nothing foresaw", unix.EINVAL, other, uid, true},
	} {
		if got := exeLookupRefused(c.errno, c.pid, c.uid); got != c.want {
			t.Errorf("%s: exeLookupRefused(%v, %d, %d) = %v, want %v", c.name, c.errno, c.pid, c.uid, got, c.want)
		}
	}
}

// Unsandboxed, the parent's lookup succeeds and nothing is recorded, so a proxy run
// normally never warns. Run under a profile with (deny process-info* (target others)) to
// see the other half; that cannot be done from a test, since sandbox_apply cannot nest.
func TestProcInfo_RecordsNoRefusalWhenThePathIsReadable(t *testing.T) {
	resetExeRefused()
	t.Cleanup(resetExeRefused)
	p, err := procInfo(int32(os.Getppid()))
	if err != nil {
		t.Skipf("the parent cannot be read here: %v", err)
	}
	if p.Exe == "" {
		t.Skip("the parent's executable cannot be read here, so this is not an unsandboxed run")
	}
	if r, ok := ExeRefused(); ok {
		t.Fatalf("recorded a refusal after reading %q: %+v", p.Exe, r)
	}
}
