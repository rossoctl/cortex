//go:build windows

package tui

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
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
	time.AfterFunc(1500*time.Millisecond, cancel)
	done := make(chan error, 1)
	go func() { done <- Run(ctx, RunOptions{Endpoint: "http://127.0.0.1:1"}) }()
	select {
	case err := <-done:
		if !errors.Is(err, tea.ErrProgramKilled) {
			t.Errorf("Run = %v, want it ended by its context", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Run did not return after its context ended: it waits for a console read")
	}
}
