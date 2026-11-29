//go:build windows

package tui

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/charmbracelet/x/term"
)

// Run with stdin redirected, from a console, ends when its context does (#2158): bubbletea's own
// console input was closed at the end and the Close waited for a console read nothing
// interrupts, so Run returned only after a key was pressed. Needs a console and a stdin that is
// not one, as `go test ... < NUL` from a console gives.
func TestRun_StdinRedirectedEndsWithItsContext(t *testing.T) {
	if term.IsTerminal(os.Stdin.Fd()) {
		t.Skip("stdin is a terminal here: run with stdin redirected")
	}
	f, err := os.OpenFile("CONIN$", os.O_RDWR, 0)
	if err != nil {
		t.Skip("no console to read")
	}
	_ = f.Close()
	ctx, cancel := context.WithCancel(context.Background())
	// timing: a live console. The hang needs bubbletea's read loop inside its console read when
	// the context ends, and bubbletea gives no event for that, so the cancel comes well after.
	time.AfterFunc(1500*time.Millisecond, cancel)
	// Without the fix Run does not return, and go test's -timeout ends the test.
	if err := Run(ctx, RunOptions{Endpoint: "http://127.0.0.1:1"}); !errors.Is(err, context.Canceled) {
		t.Errorf("Run = %v, want it ended by its context", err)
	}
}
