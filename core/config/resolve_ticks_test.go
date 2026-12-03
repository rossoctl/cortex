package config

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type waitResult struct {
	v   string
	err error
}

func startWait(ctx context.Context, path string, ticks <-chan time.Time) <-chan waitResult {
	res := make(chan waitResult, 1)
	go func() {
		v, err := WaitForCredentialFileTicks(ctx, path, ticks)
		res <- waitResult{v, err}
	}()
	return res
}

func TestWaitForCredentialFileTicks_ReadsOnTheTickAfterTheFileAppears(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cred.txt")
	ticks := make(chan time.Time)
	res := startWait(context.Background(), path, ticks)

	// Unbuffered: the send returns only after the wait has read and missed.
	ticks <- time.Time{}
	if err := os.WriteFile(path, []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The read after the first tick can already see the file, so the
	// wait may finish without taking a second tick.
	var r waitResult
	select {
	case ticks <- time.Time{}:
		r = <-res
	case r = <-res:
	}
	if r.err != nil || r.v != "v1" {
		t.Fatalf("got (%q, %v), want (\"v1\", nil)", r.v, r.err)
	}
}

func TestWaitForCredentialFileTicks_StopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	res := startWait(ctx, filepath.Join(t.TempDir(), "missing"), make(chan time.Time))
	cancel()
	r := <-res
	if !errors.Is(r.err, context.Canceled) || r.v != "" {
		t.Fatalf("got (%q, %v), want (\"\", context.Canceled)", r.v, r.err)
	}
}
