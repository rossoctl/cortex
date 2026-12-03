//go:build windows

package project

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// On Windows a project under the home folder is labelled from "~", whatever the case of the
// path, whichever separator follows the home folder, and past a long-path prefix: the full path
// put the person's account name in every label (C:\Users\<name>\src\repo). Labels use "/", as
// agentop splits them.
func TestLabel_WindowsHome(t *testing.T) {
	h := `C:\Users\dana`
	long := h + `\` + strings.Repeat(`abc\`, 75)
	for _, c := range []struct{ name, root, want string }{
		{"home", h, "~"},
		{"home, other case", `c:\users\DANA`, "~"},
		{"under home", h + `\src\repo`, "~/src/repo"},
		{"under home, other case", `c:\Users\Dana\src\repo`, "~/src/repo"},
		{"under home, forward slash", h + `/src/repo`, "~/src/repo"},
		{"long-path prefix", `\\?\` + h + `\src\repo`, "~/src/repo"},
		{"sibling prefix", `C:\Users\danax\src`, "C:/Users/danax/src"},
		{"outside home", `D:\work\repo`, "D:/work/repo"},
		{"UNC long-path prefix", `\\?\UNC\server\share\repo`, "//server/share/repo"},
	} {
		if got := Label(c.root, h); got != c.want {
			t.Errorf("%s: Label(%q) = %q, want %q", c.name, c.root, got, c.want)
		}
	}
	if got := Label(h+`\src\repo`, h+`\`); got != "~/src/repo" {
		t.Errorf("home with a trailing separator: Label = %q", got)
	}
	// A home that is a whole drive does not make every path on it a "~".
	if got := Label(`C:\work\repo`, `C:\`); got != "C:/work/repo" {
		t.Errorf("home at a drive's root: Label = %q", got)
	}
	// A long label is clipped at a separator, so it starts at a path element.
	if got := Label(long, `D:\elsewhere`); !strings.HasPrefix(got, "/") || !strings.HasSuffix(filepath.ToSlash(long), got) {
		t.Errorf("long: Label = %q, want a tail that starts at a separator", got)
	}
}

// A repo root equal to the home folder (a dotfiles repo) gives the cwd itself, whatever the case
// the cwd is written in.
func TestRoot_WindowsHomeRepoInAnotherCase(t *testing.T) {
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, "notes")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := Root(strings.ToUpper(dir), home); !strings.EqualFold(got, dir) {
		t.Errorf("Root = %q, want the cwd %q, not the home repo", got, dir)
	}
}
