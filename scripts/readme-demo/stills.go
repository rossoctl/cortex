package main

// stills renders the stills files: one still SVG for each beat. The screens come from
// the same real agentop as the animated demo, so they cannot drift from the product
// either: TestCommittedStillsAreCurrent regenerates them.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// stillSet is one stills file and the directory its stills are committed in.
type stillSet struct {
	script string
	dir    string
}

// stillSets is every stills file that -stills renders and TestCommittedStillsAreCurrent
// checks: the screens of docs/using-cortex.md, and those of docs/walkthrough.md.
var stillSets = []stillSet{
	{"stills.yaml", filepath.Join("..", "..", "docs", "assets", "agentop")},
	{"walkthrough.yaml", filepath.Join("..", "..", "docs", "assets", "walkthrough")},
}

// runStillSets renders every stills set into its committed directory or, when root is
// set, into root/<that directory's name>.
func runStillSets(root string) error {
	for _, set := range stillSets {
		dir := set.dir
		if root != "" {
			dir = filepath.Join(root, filepath.Base(set.dir))
		}
		if err := runStills(set.script, dir); err != nil {
			return fmt.Errorf("%s: %w", set.script, err)
		}
	}
	return nil
}

// runStills writes <outDir>/<beat label>.svg for each beat of each act in path.
func runStills(path, outDir string) error {
	s, err := Load(path)
	if err != nil {
		return err
	}
	return inScratch(func(home, ledger string) error {
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			return err
		}
		for i, a := range s.Acts {
			if a.Kind != "tui" {
				return fmt.Errorf("act %d (%q): stills need kind tui, got %q", i, a.Name, a.Kind)
			}
			states, err := TUIStates(a, 0, s.Grid, home, filepath.Join(ledger, fmt.Sprint(i)))
			if err != nil {
				return fmt.Errorf("act %d (%q): %w", i, a.Name, err)
			}
			for _, st := range states {
				if st.Alt == "" {
					return fmt.Errorf("act %q: beat %q needs alt text", a.Name, st.Label)
				}
				if err := writeStill(filepath.Join(outDir, st.Label+".svg"), st, s.Grid); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// writeStill emits one state as a still: no reveal, shown from start to end.
func writeStill(path string, st State, g Grid) error {
	for i := range st.Rows {
		st.Rows[i].Reveal = Reveal{}
	}
	st.At, st.Final = 0, true
	if st.Fit {
		g = fitGrid(st.Rows, g)
	}
	var b strings.Builder
	if err := emitSVG(&b, []State{st}, st.Dur, g, st.Alt); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		return err
	}
	fmt.Printf("wrote %s (%.0f KB)\n", path, float64(b.Len())/1024)
	return nil
}
