package portable

import (
	"fmt"
	"path/filepath"
	"strings"
)

// The files and directories a portable run creates, relative to the approved directory.
//
// THIS LIST IS THE APPROVAL PROMPT, and the prompt is a promise: everything listed here
// is everything that exists in the directory after a run.
// assertOnlyListedPaths, at the end of cmd/cortex's
// TestPortableRun_WritesOnlyInsideItsOwnDirectory, walks a real run's directory and
// compares the set, with no allowlist. Add a file, add a line -- in that order, because
// the test fails the other way round.
const (
	ConfigFile     = "config.yaml"
	CADirRel       = "ca"
	SessionsDirRel = "sessions"
	CostDirRel     = "cost"
	StateDBFile    = "context-guru-state.db"
	// The two files SQLite creates beside a database in WAL mode. THEY ARE IN THE
	// LISTING BECAUSE A REAL RUN CREATED THEM AND THE LISTING DID NOT NAME THEM: the
	// first end-to-end run of this mode produced exactly that failure, which is what the
	// "everything listed is everything that exists" test is for. They come and go with
	// the database's checkpoints rather than existing at all times, so the test that
	// compares the listing against the directory allows a listed path to be ABSENT and
	// never allows an unlisted one to be present.
	StateDBWALFile  = StateDBFile + "-wal"
	StateDBSHMFile  = StateDBFile + "-shm"
	DescriptorFile  = "portable.json"
	PIDFile         = "cortex.pid"
	UpdateStampFile = "last-update-check"
	GitIgnoreFile   = ".gitignore"
	// The viewer's own files, written only when its user presses `r` (a session's nickname)
	// or `y` (yank an event to a file) in `cortex --portable observe` (#2474). An install's
	// viewer keeps the same two under ~/.cortex.
	SessionMetadataFile = "session-metadata.json"
	// SessionMetadataLockFile is the lock `r` takes on it (claude.lockMetadata).
	SessionMetadataLockFile = "." + SessionMetadataFile + ".lock"
	EventsDirRel            = "agentop-events"
	// EditsDirRel holds the pipeline observe's `e` hands the editor, kept as a recovery copy,
	// and the config it checks before writing (edit.SetTempDir).
	EditsDirRel = "edits"
	// PluginsDirRel holds the script plugins `script install` copies and the SDK they import
	// (#2474). Made by script install, or by the proxy once it runs a script (the SDK and the
	// reloader's watch), which it does only with the user's consent at start (#2478). An install
	// keeps them in ~/.cortex/plugins.
	PluginsDirRel = "plugins"
)

// Entry is one line of the approval listing: the path, and what it holds.
type Entry struct {
	// Rel is the path relative to the approved directory, with a trailing "/" for a
	// directory so the listing reads as a listing.
	Rel string
	// Mode is the permission the run creates it with, printed because "0700" next to
	// "raw prompts and completions" is the sentence that answers the question a reader
	// of this prompt is actually asking.
	Mode string
	// What it holds, in the words a person evaluating this would want.
	What string
}

// Listing is every path a portable run creates, in the order the prompt prints them.
//
// Ordered most-interesting first rather than alphabetically: somebody reading this is
// deciding whether to approve it, and "raw prompts and completions" is the line that
// decides, not ".gitignore".
//
// withContextGuru is whether THIS BINARY registered the context-guru plugin, because
// plugins are opt-in build tags: a build without it generates a config that does not name
// it, so three of the lines below describe files that can never appear. The prompt is a
// promise about what will exist, and a promise that over-declares is still wrong -- it
// tells somebody evaluating this that a database of summaries made from their
// conversation is about to be written when nothing will write one.
func Listing(withContextGuru bool) []Entry {
	out := []Entry{
		{ConfigFile, "0600", "the config this run uses -- edit it and the proxy reloads"},
		{SessionsDirRel + "/", "0700", "session history: raw prompts and completions"},
		{CostDirRel + "/", "0700", "cost ledger: per-minute token and dollar totals, no message text"},
		{CADirRel + "/", "0700", "the TLS bridge's CA certificate (the CA built into cortex, no key) and its trust bundle"},
		{DescriptorFile, "0600", "what this directory is: its path, pid, version and addresses"},
		{PIDFile, "0600", "the serving process's pid, so another shell can stop it"},
		{UpdateStampFile, "0600", "when this build last looked for a newer release"},
		{SessionMetadataFile, "0600", "session nicknames, once you name one with r in observe"},
		{SessionMetadataLockFile, "0600", "the lock r takes while it writes the file above"},
		{EventsDirRel + "/", "0700", "events you yank to a file with y in observe"},
		{EditsDirRel + "/", "0700", "the pipeline you edit with e in observe, kept as a recovery copy"},
		{PluginsDirRel + "/", "0700", "script plugins (script install); their scripts run only if you agree at start"},
		{GitIgnoreFile, "0644", "one \"*\" line, so git never offers to commit any of the above"},
	}
	if !withContextGuru {
		return out
	}
	// Inserted after the cost ledger, keeping the "most interesting first" order: this is
	// text made from the user's conversation, so it belongs beside the session history
	// rather than after the bookkeeping files.
	cg := []Entry{
		{StateDBFile, "0600", "context-guru's per-session state: summaries it made from the conversation"},
		{StateDBWALFile, "0600", "SQLite's write-ahead log for the file above, and its shared-memory"},
		{StateDBSHMFile, "0600", "index. Both are SQLite's, come and go with its checkpoints"},
	}
	at := 3 // after config.yaml, sessions/ and cost/
	return append(append(append([]Entry{}, out[:at]...), cg...), out[at:]...)
}

// ListedPaths is Listing's paths with the trailing slashes removed, for the test that
// compares the listing against what a run actually created.
func ListedPaths(withContextGuru bool) []string {
	l := Listing(withContextGuru)
	out := make([]string, 0, len(l))
	for _, e := range l {
		out = append(out, strings.TrimSuffix(e.Rel, "/"))
	}
	return out
}

// GitIgnoreBody is what GitIgnoreFile holds: a comment and "*", which ignores every file
// in the directory INCLUDING ITSELF, so `git status` says nothing and `git add -A` in a
// checkout cannot commit the session history. The repository's own .gitignore is never
// touched -- that would be a write outside the approved directory.
const GitIgnoreBody = "# Cortex portable mode. Everything here is disposable.\n*\n"

// RefuseDir reports why dir may not be used as a portable directory, or "" when it may.
//
// These are the refusals that make `--portable rm` safe to implement as an os.RemoveAll
// of a path derived from $PWD. Each one is a directory whose deletion would be a
// catastrophe rather than a cleanup, or a path that would fail at a distance:
//
//   - dir IS the working directory. `rm` would delete the user's project.
//   - dir is $HOME, or contains it. Same, worse.
//   - dir is the root, or its parent is the root. /.cortex-portable is not a trial.
//   - dir is ~/.cortex or inside it. That is an INSTALLED Cortex's directory, holding
//     its config, its CA private key and its session history. This is the refusal that
//     the ".cortex" name in issue #2304 would have made load-bearing; see DirName.
//   - the path contains ${ or a newline. config.Load expands ${VAR} in the YAML it reads
//     and the template writes this path into YAML, so such a path produces a config that
//     either fails to load or loads as something else -- a failure a long way from its
//     cause, in a file the user did not write.
//
// NOT REFUSED, though the prototype refused them: a double quote and a BACKSLASH. The
// template writes the path as a YAML SINGLE-quoted scalar (YAMLSingleQuoted), where a
// backslash is a plain character and the only escape is a doubled single quote. Refusing
// a backslash would refuse every path on Windows, which is a supported platform here --
// and it is exactly the bug #1520 fixed in the --local template, where double quotes
// turned C:\Users\me\.cortex\ca into escape sequences and the config did not load. The
// quoting is the fix; the refusal would be a regression.
//
// home and cortexDir are passed in rather than resolved here, because this package is
// write-free and side-effect-free and a table test has to be able to drive every row
// without a real home directory. Empty home means "no resolvable home", which drops the
// two rows that need one rather than refusing everything.
func RefuseDir(dir, pwd, home, cortexDir string) string {
	if dir == "" {
		return "no directory was resolved"
	}
	if bad := badChars(dir); bad != "" {
		return fmt.Sprintf("the path %q contains %s, which Cortex's config loader expands or "+
			"YAML quoting mangles: the generated config would fail to load, or load as something "+
			"else. Run from a directory whose path has neither", dir, bad)
	}
	clean := filepath.Clean(dir)
	if pwd != "" && clean == filepath.Clean(pwd) {
		return fmt.Sprintf("%s is the working directory itself, not a directory inside it; "+
			"`--portable rm` deletes what it is pointed at, and that must never be your project", clean)
	}
	if clean == string(filepath.Separator) || filepath.Dir(clean) == string(filepath.Separator) {
		return fmt.Sprintf("%s is at the root of the filesystem; run from a directory you own", clean)
	}
	if home != "" {
		h := filepath.Clean(home)
		if clean == h {
			return fmt.Sprintf("%s is your home directory; a portable run creates a directory "+
				"INSIDE the one you are in, and `--portable rm` deletes what it is pointed at", clean)
		}
		// under(h, clean): the HOME is inside the candidate, i.e. the candidate is a
		// parent of it. Not the other way round -- a directory inside $HOME is fine and
		// common (in a container or a VM image $HOME IS the workspace), which is the
		// reversal the prototype made after refusing it.
		if under(h, clean) {
			return fmt.Sprintf("%s contains your home directory %s; `--portable rm` deletes what "+
				"it is pointed at", clean, h)
		}
	}
	if cortexDir != "" {
		c := filepath.Clean(cortexDir)
		// BOTH directions. Inside it (under(clean, c)): `rm` would delete part of an
		// install. Containing it (under(c, clean)): `rm` would delete the whole install.
		if clean == c || under(clean, c) || under(c, clean) {
			return fmt.Sprintf("%s is an installed Cortex's own directory (%s) or inside it. That "+
				"holds the install's config, its CA private key and its session history; portable "+
				"mode will not write there and `--portable rm` must never delete it. Run from "+
				"another directory", clean, c)
		}
	}
	return ""
}

// under reports whether p is inside dir. filepath.Rel rather than a string prefix, so
// /home/u/.cortex-old cannot pass for /home/u/.cortex -- the same reasoning
// cmd/cortex's pathUnder gives, restated here because this package depends on nothing.
func under(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// badChars names the characters in dir that make it unusable, or "".
//
// Two, not four. See RefuseDir's comment for why a backslash and a double quote are
// deliberately absent.
func badChars(dir string) string {
	var found []string
	for _, c := range []struct {
		s, name string
	}{
		{"${", `"${"`},
		{"\n", "a newline"},
	} {
		if strings.Contains(dir, c.s) {
			found = append(found, c.name)
		}
	}
	return strings.Join(found, " and ")
}

// YAMLSingleQuoted is s as a YAML single-quoted scalar: a backslash is a plain character
// and the only escape is a doubled single quote, so C:\Users\me\.cortex-portable reads
// back unchanged.
//
// The same function as cmd/cortex's yamlSingleQuoted, and deliberately a second copy
// rather than an export of that one: this package is in core, which cannot import
// cmd/cortex (the dependency goes the other way), and the function is three lines.
// TestPortableConfig_QuotingMatchesTheLocalTemplate holds the two in step.
func YAMLSingleQuoted(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}
