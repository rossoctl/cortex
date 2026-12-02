package audits

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// ------------------------------------------- replace targets in the images
//
// `go mod download` reads the go.mod of every replace target, so a Dockerfile
// that builds a module must COPY each one into its build context — before any
// source, because the download layer runs first. Miss one and the layer fails
// with "reading ../<dir>/go.mod: no such file or directory", which no local
// build, no `go vet`, and no unit test sees: it happens only inside `docker
// build`, which CI runs on a push and a tag. Adding a replace to cmd/cortex is
// therefore a two-file change, and this is the test that says so.
//
// Found the hard way: `cortex` gained `replace … cmd/agentop => ../agentop` and
// both images broke, with the failure landing on main rather than on the PR.

// dockerfileModules are the Dockerfiles that build a Go module here, each with
// the module directory it builds. Both of these build cmd/cortex; cortex-envoy
// builds its own module and has its own replace set.
var dockerfileModules = map[string]string{
	"cmd/cortex/Dockerfile":      "cmd/cortex",
	"cmd/cortex-cpex/Dockerfile": "cmd/cortex",
}

// replaceLine matches a local-path replace: `github.com/x/y => ../z`. Only
// filesystem targets matter — a replace pointing at another module version
// needs nothing copied.
var replaceLine = regexp.MustCompile(`^\s*(\S+)\s+=>\s+(\.\.?/\S+)\s*$`)

func TestDockerfilesCopyEveryReplaceTarget(t *testing.T) {
	for dockerfile, moduleDir := range dockerfileModules {
		t.Run(dockerfile, func(t *testing.T) {
			df := readRepoFile(t, dockerfile)
			targets := localReplaceTargets(t, moduleDir)
			if len(targets) == 0 {
				t.Fatalf("fixture: %s/go.mod has no local replace targets, so this test proves nothing", moduleDir)
			}
			for _, dir := range targets {
				// The go.mod, for the download layer. Checked as a COPY of the
				// file itself rather than of the directory: the directory
				// arrives later, after `go mod download` has already run.
				if !strings.Contains(df, "COPY "+dir+"/go.mod") {
					t.Errorf(`%s does not COPY %s/go.mod

  %s/go.mod replaces a module with %s, and `+"`go mod download`"+` reads that
  module's go.mod. Without it the download layer fails inside docker build —
  which only CI's image jobs run, so it does not show up on a local build or in
  any unit test. Add, before the `+"`go mod download`"+` line:

    COPY %s/go.mod %s/go.sum %s/`,
						dockerfile, dir, moduleDir, dir, dir, dir, dir)
				}
				// And the sources, for the build itself.
				if !copiesTree(df, dir) {
					t.Errorf(`%s does not COPY %s/ (the sources)

  The download layer only needs the go.mod; the build needs the package. Add,
  after it:

    COPY %s/ %s/`, dockerfile, dir, dir, dir)
				}
			}
		})
	}
}

// copiesTree reports whether df copies dir's sources, directly or through an
// ancestor.
//
// Through an ancestor matters: `COPY core/ core/` brings core/storage/redis
// with it, so that replace target needs no COPY of its own — only its go.mod,
// which the download layer copies before any directory exists.
func copiesTree(df, dir string) bool {
	for d := dir; d != "." && d != "/"; d = filepath.ToSlash(filepath.Dir(d)) {
		if strings.Contains(df, "COPY "+d+"/ "+d+"/") {
			return true
		}
	}
	return false
}

// localReplaceTargets is the directories that moduleDir's go.mod replaces with
// a filesystem path, expressed relative to the repo root — which is what a
// Dockerfile COPY takes.
func localReplaceTargets(t *testing.T, moduleDir string) []string {
	t.Helper()
	var dirs []string
	for _, line := range strings.Split(readRepoFile(t, filepath.Join(moduleDir, "go.mod")), "\n") {
		m := replaceLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		// ../../core from cmd/cortex is core at the root. Cleaned through the
		// module directory so the answer is a COPY argument, not a go.mod one.
		rel := filepath.ToSlash(filepath.Clean(filepath.Join(moduleDir, m[2])))
		if strings.HasPrefix(rel, "..") {
			t.Fatalf("%s/go.mod replaces %s with %s, which is outside the repo", moduleDir, m[1], m[2])
		}
		dirs = append(dirs, rel)
	}
	return dirs
}

// readRepoFile reads a path relative to the repo root. These tests run in
// core/audits, two levels down.
func readRepoFile(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", rel))
	if err != nil {
		t.Fatalf("reading %s: %v", rel, err)
	}
	return string(b)
}
