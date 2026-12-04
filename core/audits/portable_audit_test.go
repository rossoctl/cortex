package audits

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os/exec"
	"strings"
	"testing"
)

// The structural guarantees behind portable mode. Two of the three checks the prototype
// on cortex-live-distribution used, adapted to a flag inside cortex rather than a
// separate module; the third -- a decoy $HOME fingerprinted across a real run -- is
// TestPortableRun_WritesOnlyInsideItsOwnDirectory in cmd/cortex, and it is the one that
// actually proves the property. These two are what make a MIGRATION of a writer into the
// write-free package fail, which a fingerprint of today's code cannot.

// portablePkg is the write-free package, as `go list` names it.
const portablePkg = "github.com/rossoctl/cortex/core/portable"

// TestPortableIsWriteFree walks core/portable's import graph and fails if it reaches a
// package that writes.
//
// AN IMPORT-GRAPH RULE AND NOT ONLY A SOURCE SCAN, because a source scan would not catch
// the migration that matters: a call to a helper in another package contains no
// os.Create of its own, so the scan passes while the guarantee quietly dies. The
// prototype names this exact failure -- it was why its client half was forbidden to
// IMPORT its writers rather than merely forbidden to call os.Create.
//
// The list is of package PATH FRAGMENTS that write. It is short because core/portable's
// own imports are short; the test fails on a new dependency it does not recognise as
// read-only, rather than passing on anything not on a deny list, which is the direction
// that cannot rot.
func TestPortableIsWriteFree(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skipf("no go toolchain: %v", err)
	}
	cmd := exec.Command("go", "list", "-deps", portablePkg)
	cmd.Dir = "../../core"
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list -deps %s: %v", portablePkg, err)
	}
	deps := strings.Fields(string(out))
	if len(deps) == 0 {
		t.Fatal("go list -deps returned nothing; an empty walk is how this audit becomes a " +
			"no-op that reports success")
	}
	// Every non-stdlib dependency core/portable is allowed. ALLOWED, not denied: a
	// package added here has to be looked at, which is the whole point.
	//
	// Note what is NOT here and might look harmless: core/config (it reads files, and
	// portable's config template is a string, so it needs none of it), core/tlsbridge
	// (it GENERATES a CA, which is a write), and anything under cmd/.
	allowed := map[string]bool{portablePkg: true}
	var unexpected []string
	for _, d := range deps {
		if !strings.Contains(d, ".") || !strings.HasPrefix(d, "github.com/") {
			continue // stdlib, and anything else without a domain
		}
		if !allowed[d] {
			unexpected = append(unexpected, d)
		}
	}
	if len(unexpected) > 0 {
		t.Errorf("core/portable now depends on %v.\n\nThat package is the write-free half of "+
			"portable mode: the client paths (`cortex --portable exec`, `--portable env`) reach "+
			"only it, and they promise to write nothing anywhere. If the new dependency genuinely "+
			"writes nothing, add it to `allowed` above and say why in this test. If it writes, the "+
			"call belongs in cmd/cortex instead -- let the COMMAND call both rather than letting "+
			"one import the other.", unexpected)
	}
}

// TestPortableWritersAreTheDeclaredSet is the prototype's "one named rule per writing
// package, because a list in a comment drifts and a failing test does not".
//
// It scans core/portable's own source for a write call, with an EMPTY allowlist. The
// import-graph rule above catches a writer reached indirectly; this catches one written
// inline, which is the easier mistake.
func TestPortableWritersAreTheDeclaredSet(t *testing.T) {
	// The calls that create, truncate, rename or remove something. os.ReadFile and
	// os.ReadDir are deliberately absent: reading is not writing, and the descriptor
	// reader and the config template both read.
	writeCalls := map[string]bool{
		"Create": true, "CreateTemp": true, "WriteFile": true, "OpenFile": true,
		"Mkdir": true, "MkdirAll": true, "MkdirTemp": true, "Remove": true,
		"RemoveAll": true, "Rename": true, "Truncate": true, "Chmod": true,
		"Chown": true, "Symlink": true, "Link": true, "WriteString": true,
	}
	files := sourceFiles(t)
	scanned := 0
	for _, path := range files {
		if !strings.Contains(filepath_ToSlash(path), "core/portable/") {
			continue
		}
		scanned++
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parsing %s: %v", path, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			if (pkg.Name == "os" || pkg.Name == "ioutil") && writeCalls[sel.Sel.Name] {
				t.Errorf("%s:%d calls %s.%s. core/portable writes NOTHING: it is the package the "+
					"portable client paths reach, and they promise to write nothing anywhere. The "+
					"allowlist for this rule is empty on purpose -- move the call to cmd/cortex.",
					path, fset.Position(call.Pos()).Line, pkg.Name, sel.Sel.Name)
			}
			return true
		})
	}
	if scanned == 0 {
		t.Fatal("no core/portable source files were scanned; an empty scan is how this audit " +
			"becomes a no-op that reports success")
	}
}

// filepath_ToSlash keeps this file free of a second filepath import, since sourceFiles
// already returns slash-ish relative paths on Unix and this normalises Windows.
func filepath_ToSlash(p string) string { return strings.ReplaceAll(p, "\\", "/") }
