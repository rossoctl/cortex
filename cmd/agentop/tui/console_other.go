//go:build !windows

package tui

import "io"

// consoleInput is nil: elsewhere bubbletea's own /dev/tty handling ends cleanly. See
// console_windows.go.
func consoleInput() io.Reader { return nil }
