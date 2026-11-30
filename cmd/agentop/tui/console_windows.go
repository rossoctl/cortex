//go:build windows

package tui

import (
	"io"
	"os"

	"github.com/charmbracelet/x/term"
)

// consoleInput is the console's own input when stdin is not a terminal (agentop started from a
// console with stdin redirected or piped), opened here and never closed; nil otherwise.
//
// bubbletea opens CONIN$ itself in that case and closes it when the program ends. On Windows
// that Close waits for the read loop's console read, which nothing interrupts: after q or Ctrl+C
// the screen was restored but the process stayed alive until a key was pressed, and that key was
// swallowed (#2158). Passed in with tea.WithInput, the file is bubbletea's to read and not to
// close, and the process exits after Run anyway. With no console at all the open fails and
// bubbletea's own handling is left as it was.
func consoleInput() io.Reader {
	if term.IsTerminal(os.Stdin.Fd()) {
		return nil
	}
	f, err := os.OpenFile("CONIN$", os.O_RDWR, 0)
	if err != nil {
		return nil
	}
	return f
}
