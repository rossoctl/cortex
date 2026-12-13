package worker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestEnvironInherited_RunsNoLoginShell (CodeRabbit on #2478): a portable Cortex's scripts get
// the PATH the proxy has, and the login shell, whose profiles can write anywhere, is never run.
// A control shows Environ does run it, so the stamp would show a run.
func TestEnvironInherited_RunsNoLoginShell(t *testing.T) {
	dir := t.TempDir()
	stamp := filepath.Join(dir, "profile-stamp")
	shell := filepath.Join(dir, "sh")
	body := "#!/bin/sh\necho ran >> '" + stamp + "'\necho PATH=/from/login\n"
	if err := os.WriteFile(shell, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", shell)
	reset := func() {
		loginPathMu.Lock()
		loginPathVal, loginPathTried = "", time.Time{}
		loginPathMu.Unlock()
	}
	reset()
	t.Cleanup(reset)

	got := EnvironInherited([]string{"HOME=/h", "PATH=/usr/bin"}, "")
	if strings.Join(got, " ") != "HOME=/h PATH=/usr/bin" {
		t.Errorf("EnvironInherited = %q, want the base PATH", got)
	}
	if _, err := os.Stat(stamp); err == nil {
		t.Error("EnvironInherited ran the login shell: its profile wrote " + stamp)
	}

	reset()
	_ = Environ([]string{"HOME=/h", "PATH=/usr/bin"}, "")
	if _, err := os.Stat(stamp); err != nil {
		t.Skip("control: Environ did not run this SHELL here, so the check above proves nothing on this machine")
	}
}
