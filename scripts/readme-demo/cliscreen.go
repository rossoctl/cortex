package main

// cliscreen runs a cortex command line, such as cortex cost, against the capture's session
// API, and draws what it printed as a terminal screen. The command is the real one: the
// same code that a cortex on a laptop runs, so its output on the screen changes when the
// command's output does.

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/mattn/go-runewidth"

	"github.com/rossoctl/cortex/cmd/agentop/cli"
)

// cliMu holds os.Stdout and os.Stderr for one command at a time.
var cliMu sync.Mutex

// RunCLI runs line, which starts with "cortex", against the capture's session API and
// returns what it printed. --endpoint is added, so it never asks the operator's own Cortex.
func (c *Capturer) RunCLI(line string) (string, error) {
	args := strings.Fields(line)
	if len(args) < 2 || args[0] != "cortex" {
		return "", fmt.Errorf("shell %q: a shell beat runs a cortex command, such as cortex cost", line)
	}
	cliMu.Lock()
	defer cliMu.Unlock()
	r, w, err := os.Pipe()
	if err != nil {
		return "", err
	}
	out := make(chan []byte)
	go func() {
		b, _ := io.ReadAll(r)
		out <- b
	}()
	// The commands write to os.Stdout and os.Stderr, as a process would: one pipe holds
	// both, in the order a terminal shows them.
	stdout, stderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = w, w
	code := cli.Main([]string{"cortex"}, append(args[1:], "--endpoint", c.ts.URL))
	os.Stdout, os.Stderr = stdout, stderr
	_ = w.Close()
	text := string(<-out)
	_ = r.Close()
	if code != 0 {
		return "", fmt.Errorf("%s exited %d:\n%s", line, code, text)
	}
	return text, nil
}

// cliRows draws a command line and its output as a terminal does: the prompt and the
// command, the output under it, and a prompt after it. A line is not wrapped: the still
// is as wide as its longest line (State.Fit).
func cliRows(line, output string) []Row {
	prompt := func(cmd string) Row {
		runs := []Run{{Text: "$ ", FG: promptFG, Bold: true}}
		if cmd != "" {
			runs = append(runs, Run{Text: cmd, FG: defaultFG})
		}
		return Row{Runs: runs}
	}
	rows := []Row{prompt(line)}
	for _, l := range strings.Split(strings.TrimRight(output, "\n"), "\n") {
		l = strings.ReplaceAll(l, "\t", "    ")
		if l == "" {
			rows = append(rows, Row{})
			continue
		}
		rows = append(rows, Row{Runs: []Run{{Text: l, FG: defaultFG}}})
	}
	return append(rows, prompt(""))
}

// fitGrid is g as small as a command's output: as many rows as it has, and as wide as its
// longest line, or g's width if that is wider.
func fitGrid(rows []Row, g Grid) Grid {
	g.Rows = len(rows)
	for _, r := range rows {
		g.Cols = max(g.Cols, runewidth.StringWidth(PlainText(r.Runs)))
	}
	return g
}
