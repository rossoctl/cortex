// Package project names the project an agent process works in: the git repo root of its cwd.
package project

import (
	"bufio"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/rossoctl/cortex/core/model"
)

// MaxLabelLen caps a label, in runes. Label keeps the TAIL, as a path's leaf is its distinct end.
const MaxLabelLen = 256

// maxDepth bounds the walk up from dir.
const maxDepth = 64

// Root returns the git repo root that holds dir. A linked worktree gives its main repo.
// A submodule or a bare common dir gives the level that holds the .git file. No repo, or a
// repo root equal to home (a dotfiles repo), gives dir itself. A dir of "/" or one that is not
// absolute gives "". A .git lookup error other than non-existence stops the walk at that level.
func Root(dir, home string) string {
	dir = filepath.Clean(dir)
	if !filepath.IsAbs(dir) || dir == "/" {
		return ""
	}
	root := dir
	for level, i := dir, 0; i < maxDepth; i++ {
		fi, err := os.Lstat(filepath.Join(level, ".git"))
		if err == nil {
			root = level
			if fi.Mode().IsRegular() {
				if main := mainRepo(level); main != "" {
					root = main
				}
			}
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			break
		}
		parent := filepath.Dir(level)
		if parent == level {
			break
		}
		level = parent
	}
	if home != "" && samePath(root, filepath.Clean(home)) {
		return dir
	}
	return root
}

// samePath reports whether a and b name the same path as written: on Windows without regard to
// case, as its file system has it ("c:\Users\Dana" is "C:\users\dana").
func samePath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// isSeparator reports whether c ends a path element: "/" anywhere, and on Windows "\" too.
func isSeparator(c byte) bool { return c == '/' || c == filepath.Separator }

// mainRepo reads the .git file at level and returns the main repo of a linked worktree, or "".
func mainRepo(level string) string {
	gitdir := firstLine(filepath.Join(level, ".git"))
	if !strings.HasPrefix(gitdir, "gitdir: ") {
		return ""
	}
	x := strings.TrimSpace(strings.TrimPrefix(gitdir, "gitdir: "))
	if !filepath.IsAbs(x) {
		x = filepath.Join(level, x)
	}
	common := firstLine(filepath.Join(x, "commondir"))
	if common == "" {
		return "" // a submodule: no commondir
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(x, common)
	}
	common = filepath.Clean(common)
	if filepath.Base(common) != ".git" {
		return "" // a bare common dir has no work tree to name
	}
	return filepath.Dir(common)
}

// firstLine reads only a regular file. O_NONBLOCK keeps open(2) from blocking on a FIFO, and
// the fstat check closes the gap between a Lstat and the open.
func firstLine(path string) string {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return ""
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	s := bufio.NewScanner(f)
	s.Scan()
	return strings.TrimSpace(s.Text())
}

// Label turns a repo root into a display label: the home prefix becomes "~", control runes
// are replaced, and the result is capped at MaxLabelLen runes. Its separator is "/", on Windows
// too, so agentop splits every label the same way. A non-empty label starts with "/" or "~", or
// on Windows with a drive ("D:/work/repo") for a root outside the home folder.
//
// On Windows home is matched without case and before either separator, and a long-path prefix
// (\\?\) is read past, so a project under C:\Users\<name> is "~/src/repo": the full path put the
// person's account name in every label. KNOWN LIMITS: the folder's 8.3 short name
// (C:\Users\DANA~1) and a home reached another way (a UNC share) are not matched.
func Label(root, home string) string {
	if root == "" {
		return ""
	}
	root = withoutLongPathPrefix(root)
	home = strings.TrimRight(home, `/`+string(filepath.Separator))
	// Not a home that is a whole volume ("C:\" trimmed to "C:"): that would make every path on
	// the drive a "~".
	if n := len(home); home != "" && home != filepath.VolumeName(home) && len(root) >= n &&
		samePath(root[:n], home) && (len(root) == n || isSeparator(root[n])) {
		root = "~" + root[n:]
	}
	return clip(model.SanitizeControlRunes(filepath.ToSlash(root)))
}

// withoutLongPathPrefix is a Windows path without its \\?\ prefix, which some programs write
// (a canonicalized cwd): \\?\C:\x is C:\x and \\?\UNC\server\share is \\server\share.
func withoutLongPathPrefix(p string) string {
	if runtime.GOOS != "windows" {
		return p
	}
	if rest, ok := strings.CutPrefix(p, `\\?\UNC\`); ok {
		return `\\` + rest
	}
	return strings.TrimPrefix(p, `\\?\`)
}

// clip keeps the last MaxLabelLen runes, then drops the runes before the first "/" so the
// label starts at a path element. A tail with no "/" becomes "/" and the last MaxLabelLen-1 runes.
func clip(s string) string {
	r := []rune(s)
	if len(r) <= MaxLabelLen {
		return s
	}
	tail := string(r[len(r)-MaxLabelLen:])
	if i := strings.IndexByte(tail, '/'); i >= 0 {
		return tail[i:]
	}
	return "/" + string(r[len(r)-MaxLabelLen+1:])
}
