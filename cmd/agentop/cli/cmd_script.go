package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/rossoctl/cortex/cmd/agentop/apiclient"
	"github.com/rossoctl/cortex/cmd/agentop/edit"
	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/fsutil"
	"github.com/rossoctl/cortex/core/plugins/script/catalog"
	"github.com/rossoctl/cortex/core/portable"
)

const scriptUsage = `cortex script — the script plugins Cortex ships
Usage:
  cortex script list [--json] [--config PATH]
  cortex script install <name> [--config PATH]
  cortex script remove <name> [--config PATH]

Each script plugin in this release is a folder of scripts with its own settings.
Installing one copies the folder to ~/.cortex/plugins/<name>/ and adds a script
slot for it to the config, so it runs on every request without a restart.

"list" shows every one and its state: not installed, installed, outdated (an
earlier release's copy), modified (its files were edited), or incomplete (only
the slot or only the folder is there). With Cortex running it also shows how many
of the slot's scripts loaded.

"install" waits for Cortex to load the slot and checks that every script in it
started. If one did not, it takes back what it added and says why. Run again, it
updates an outdated copy and leaves a current one alone. A modified copy is
refused: remove it first.

"remove" takes out the slot, then the files. It refuses a folder holding a file
install did not write.
`

// scriptRecord is the file, inside an installed entry's folder, that says what
// install wrote there. Its leading "." keeps the slot from running it.
const scriptRecord = ".agentop-install.json"

// scriptLoadWait bounds how long install waits, after the reload, for the slot to
// report its scripts. A var so a test can shorten it.
var scriptLoadWait = 10 * time.Second

type installRecord struct {
	Version string            `json:"version"`
	Files   map[string]string `json:"files"` // name -> sha256 hex
}

// scriptState is one of the five states list reports.
type scriptState string

const (
	stateNotInstalled scriptState = "not installed"
	stateInstalled    scriptState = "installed"
	stateOutdated     scriptState = "outdated"
	stateModified     scriptState = "modified"
	stateIncomplete   scriptState = "incomplete"
)

// scriptStatus is one entry as list shows it. Its JSON is what other tools read,
// so the field names are pinned by a test.
type scriptStatus struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	State       scriptState `json:"state"`
	FailClosed  bool        `json:"failClosed"`
	// Loaded and NotStarted are the slot's counts from the running proxy, absent
	// when no proxy answered or it runs no slot for this entry.
	Loaded     *int `json:"loaded,omitempty"`
	NotStarted *int `json:"notStarted,omitempty"`
	// Scripts is how many scripts the entry has: what Loaded should reach.
	Scripts int `json:"scripts"`
}

// scriptTarget is what every action works on.
type scriptTarget struct {
	cfg      *config.Config
	path     string // the config file
	statsURL string // "" when no proxy answers
	apiURL   string // the session API, "" when no proxy answers
	root     string // ~/.cortex/plugins
}

func runScript(args []string, stdout, stderr io.Writer) int {
	action := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		action, args = args[0], args[1:]
	}
	switch action {
	case "", "help":
		fmt.Fprint(stdout, portableScriptUsage())
		if action == "" {
			return 2
		}
		return 0
	case "list":
		return scriptList(args, stdout, stderr)
	case "install":
		return scriptInstall(args, stdout, stderr)
	case "remove":
		return scriptRemove(args, stdout, stderr)
	}
	fmt.Fprintf(stderr, "cortex script: unknown action %q\n\n", action)
	fmt.Fprint(stderr, portableScriptUsage())
	return 2
}

// scriptFlags parses an action's flags around at most one positional name.
func scriptFlags(name string, args []string, stdout, stderr io.Writer, wantName bool) (cfgPath, entry string, asJSON bool, code int, ok bool) {
	flags := flag.NewFlagSet("script "+name, flag.ContinueOnError)
	p := flags.String("config", "", configFlagUsage())
	j := new(bool)
	if name == "list" {
		j = flags.Bool("json", false, "print JSON for another program to read")
	}
	pos, code, ok := actionFlags(flags, args, stdout, stderr, portableScriptUsage)
	if !ok {
		return "", "", false, code, false
	}
	if wantName != (len(pos) == 1) || len(pos) > 1 {
		if wantName {
			fmt.Fprintf(stderr, "cortex script %s: want one name: %s\n", name, scriptCmd(name+" <name>"))
		} else {
			fmt.Fprintf(stderr, "cortex script %s: takes no arguments\n", name)
		}
		return "", "", false, 2, false
	}
	if wantName {
		entry = pos[0]
	}
	return *p, entry, *j, 0, true
}

func loadScriptTarget(cfgPath string) (scriptTarget, error) {
	cfg, path, statsURL, err := serverTarget(cfgPath)
	if err != nil {
		return scriptTarget{}, err
	}
	root, err := scriptRoot()
	if err != nil {
		return scriptTarget{}, err
	}
	// ONE TARGET. In portable mode the plugins folder is always this directory's, so a
	// --config naming another Cortex's file (an install's, say) would get a slot pointing at
	// scripts that Cortex never looks for (CodeRabbit on #2478). Only this directory's own
	// config pairs with its folder.
	if portableReq.On {
		if own, ok := portableOwnDir(); ok {
			// By file, not by spelling: ./.cortex-portable/config.yaml is this directory's
			// config as much as its absolute path is (CodeRabbit on #2478).
			if cfgPath != "" && !sameFileAt(path, own.Config) {
				return scriptTarget{}, errors.New(portableSpell("cortex --portable script: --config " + path +
					" is not this directory's config, and portable scripts go only in ./" + portable.DirName +
					"/plugins, which that Cortex does not read. Drop --config, or run cortex script for an install"))
			}
			// The change is checked in this directory's edits/, however the config was named:
			// serverTarget sets it only when --config is omitted (CodeRabbit on #2478).
			edit.SetTempDir(own.Edits)
		}
	}
	t := scriptTarget{cfg: cfg, path: path, statsURL: statsURL, root: root}
	if statsURL != "" {
		t.apiURL = dialURL(cfg.Listener.SessionAPIAddr)
	}
	return t, nil
}

// portableScriptUsage is scriptUsage, with a first paragraph in portable mode saying where
// scripts are copied instead of ~/.cortex/plugins (clawgenti on #2478).
func portableScriptUsage() string {
	if !portableReq.On {
		return scriptUsage
	}
	return portableSpell("In portable mode (cortex --portable script): installing copies the folder to\n"+
		"this directory's ./"+portable.DirName+"/plugins/<name>/ and adds its slot to\n"+
		"./"+portable.DirName+"/config.yaml (or --config PATH), not ~/.cortex.\n\n") +
		// The body too: it named `cortex script ...` and ~/.cortex/plugins (CodeRabbit on #2478).
		portableUsageText(strings.ReplaceAll(scriptUsage, "~/.cortex/plugins/<name>/",
			"./"+portable.DirName+"/plugins/<name>/"))
}

// sameFileAt reports whether a and b name one file, by identity (os.SameFile), so a relative
// and an absolute spelling of the same path agree; samePath, when either cannot be stat'd.
func sameFileAt(a, b string) bool {
	fa, errA := os.Stat(a)
	fb, errB := os.Stat(b)
	if errA != nil || errB != nil {
		return samePath(a, b)
	}
	return os.SameFile(fa, fb)
}

// portableScriptsHint is what a portable user needs to know about a script that did not run:
// a portable Cortex runs the scripts in its folder only when the user agreed at its start
// (clawgenti on #2478). "" with portable mode off.
func portableScriptsHint() string {
	if !portableReq.On {
		return ""
	}
	return portableSpell(" A portable Cortex runs scripts only when you agree as it starts: restart it " +
		"(cortex --portable) and answer y, or start it with --portable-scripts.")
}

// scriptCmd is a script command line for the user to run: `cortex script ARGS`, or in
// portable mode `cortex --portable script ARGS` (spelled as the binary is named), so a hint
// keeps the user in this directory's plugins folder. Unchanged with portable mode off.
func scriptCmd(args string) string {
	if portableReq.On {
		return portableSpell("cortex --portable script " + args)
	}
	return "cortex script " + args
}

// scriptRoot is the folder script plugins are copied into: ~/.cortex/plugins, or in portable
// mode this directory's ./.cortex-portable/plugins, where a portable proxy looks for them
// (script.SetRoot, #2474). A Cortex borrowed from another directory has no folder here, so
// portable mode refuses then, as server does.
func scriptRoot() (string, error) {
	if portableReq.On {
		own, ok := portableOwnDir()
		if !ok {
			return "", errors.New(portableSpellf("no portable Cortex was started in this directory, " +
				"so there is no plugins folder here. Start one with `cortex --portable`"))
		}
		// Even with --config, which skips serverTarget's check: the copy goes in here.
		if err := portableOwnLinks(own); err != nil {
			return "", err
		}
		return own.Plugins, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".cortex", "plugins"), nil
}

// findCatalogEntry is the catalog entry named name, or an error listing the names.
func findCatalogEntry(name string) (catalog.CatalogEntry, error) {
	entries, err := catalog.Catalog()
	if err != nil {
		return catalog.CatalogEntry{}, err
	}
	var names []string
	for _, e := range entries {
		if e.Name == name {
			return e, nil
		}
		names = append(names, e.Name)
	}
	return catalog.CatalogEntry{}, fmt.Errorf("no script plugin named %q; this release has: %s", name, strings.Join(names, ", "))
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// hasSlot reports whether the outbound chain has a script entry for dir, under
// any on_error.
func hasSlot(cfg *config.Config, dir string) bool {
	return slices.ContainsFunc(cfg.Pipeline.Outbound.Plugins, func(e config.PluginEntry) bool {
		return e.Name == scriptPlugin && entryDir(e) == dir
	})
}

const scriptPlugin = "script"

func entryDir(e config.PluginEntry) string {
	var c struct {
		Dir string `json:"dir"`
	}
	if len(e.Config) > 0 {
		_ = json.Unmarshal(e.Config, &c)
	}
	return c.Dir
}

func readRecord(dir string) (installRecord, bool) {
	var r installRecord
	b, err := os.ReadFile(filepath.Join(dir, scriptRecord))
	if err != nil || json.Unmarshal(b, &r) != nil {
		return installRecord{}, false
	}
	return r, true
}

// folderRecord is what dir holds as far as install is concerned. A folder with a
// record is what install wrote. One without a record that is empty, or holds
// exactly this release's files, is treated as if install had written it: the
// first is what Cortex's reloader creates for a slot it watches, the second what
// copying the files by hand leaves. present is false for no folder, or an empty
// one; ok is false for a folder install cannot account for.
func folderRecord(dir string, e catalog.CatalogEntry) (rec installRecord, present, ok bool) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return installRecord{}, false, true
	}
	if r, ok := readRecord(dir); ok {
		return r, true, true
	}
	if len(ents) == 0 {
		return installRecord{}, false, true
	}
	rec = installRecord{Files: map[string]string{}}
	for _, d := range ents {
		b, err := os.ReadFile(filepath.Join(dir, d.Name()))
		src, shipped := e.Files[d.Name()]
		if err != nil || !shipped || !bytes.Equal(b, src) {
			return installRecord{}, true, false
		}
		rec.Files[d.Name()] = sum(b)
	}
	return rec, true, true
}

// stateOf is e's state on this machine. The record says what install wrote: files
// matching it but not this release are outdated, files differing from it modified.
func stateOf(t scriptTarget, e catalog.CatalogEntry) scriptState {
	dir := filepath.Join(t.root, e.Name)
	rec, folder, ok := folderRecord(dir, e)
	slot := hasSlot(t.cfg, e.Name)
	switch {
	case !folder && !slot:
		return stateNotInstalled
	case !ok:
		return stateModified
	}
	current := len(rec.Files) == len(e.Files)
	for name, want := range rec.Files {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || sum(b) != want {
			return stateModified
		}
		if src, ok := e.Files[name]; !ok || sum(src) != want {
			current = false
		}
	}
	if !folder || !slot {
		return stateIncomplete
	}
	if current {
		return stateInstalled
	}
	return stateOutdated
}

// slotCounts is the running proxy's scripts loaded / scripts not started for the
// slot whose dir is name. ok is false when no proxy answered or it runs no such slot.
func slotCounts(ctx context.Context, apiURL, name string) (loaded, notStarted int, ok bool) {
	if apiURL == "" {
		return 0, 0, false
	}
	view, err := apiclient.New(apiURL).GetPipeline(ctx)
	if err != nil {
		return 0, 0, false
	}
	for _, p := range view.Outbound {
		if p.Name != scriptPlugin || len(p.Config) == 0 {
			continue
		}
		var c struct {
			Dir string `json:"dir"`
		}
		if json.Unmarshal(p.Config, &c) != nil || c.Dir != name {
			continue
		}
		for _, m := range p.Metrics {
			switch m.Name {
			case "scripts loaded":
				loaded = int(m.Value)
			case "scripts not started":
				notStarted = int(m.Value)
			}
		}
		return loaded, notStarted, true
	}
	return 0, 0, false
}

func scriptList(args []string, stdout, stderr io.Writer) int {
	cfgPath, _, asJSON, code, ok := scriptFlags("list", args, stdout, stderr, false)
	if !ok {
		return code
	}
	t, err := loadScriptTarget(cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "cortex script list: %v\n", err)
		return 1
	}
	entries, err := catalog.Catalog()
	if err != nil {
		fmt.Fprintf(stderr, "cortex script list: %v\n", err)
		return 1
	}
	rows := make([]scriptStatus, 0, len(entries))
	for _, e := range entries {
		r := scriptStatus{Name: e.Name, Description: e.Description, State: stateOf(t, e), FailClosed: e.FailClosed, Scripts: len(e.Scripts())}
		if l, n, ok := slotCounts(context.Background(), t.apiURL, e.Name); ok {
			r.Loaded, r.NotStarted = &l, &n
		}
		rows = append(rows, r)
	}
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{"scripts": rows})
		return 0
	}
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSTATE\tLOADED\tDESCRIPTION")
	for _, r := range rows {
		loaded := ""
		if r.Loaded != nil {
			loaded = fmt.Sprintf("%d/%d", *r.Loaded, r.Scripts)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", r.Name, r.State, loaded, r.Description)
	}
	_ = tw.Flush()
	return 0
}

// slotChange adds or removes e's slot.
func slotChange(e catalog.CatalogEntry, remove bool) edit.ConfigChange {
	ch := edit.ConfigChange{Chain: "outbound", Plugin: scriptPlugin, Match: map[string]string{"dir": e.Name}}
	if remove {
		ch.RemoveEntry = true
		return ch
	}
	ch.CreatePlugin = true
	ch.Path, ch.Value = []string{"fail_closed"}, edit.BoolValue(e.FailClosed)
	return ch
}

// slotChanges adds e's slot and its settings. A slot that does not rewrite
// responses goes ahead of the first installed slot that does: the pipeline refuses
// a response reader after a response writer, and every slot whose scripts have a
// response hook is one.
func slotChanges(e catalog.CatalogEntry, cfg *config.Config) []edit.ConfigChange {
	add := slotChange(e, false)
	if !e.RewriteResponse {
		add.Before = firstRewritingSlot(cfg)
	}
	out := []edit.ConfigChange{add}
	if e.Timeout != "" {
		out = append(out, edit.ConfigChange{Chain: "outbound", Plugin: scriptPlugin, Match: map[string]string{"dir": e.Name},
			Path: []string{"timeout"}, Value: edit.ScalarValue(e.Timeout)})
	}
	return out
}

// firstRewritingSlot is the Match of the first outbound slot of a catalog entry
// that rewrites responses, or nil. A slot of the user's own scripts is not judged:
// agentop cannot know what they declare.
func firstRewritingSlot(cfg *config.Config) map[string]string {
	entries, err := catalog.Catalog()
	if err != nil {
		return nil
	}
	for _, p := range cfg.Pipeline.Outbound.Plugins {
		if p.Name != scriptPlugin {
			continue
		}
		dir := entryDir(p)
		if slices.ContainsFunc(entries, func(e catalog.CatalogEntry) bool { return e.Name == dir && e.RewriteResponse }) {
			return map[string]string{"dir": dir}
		}
	}
	return nil
}

// priorFiles is what dir held before writeFiles changed it, so a failed update can
// be put back: each file's bytes and mode, by name, and the record.
type priorFiles struct {
	files  map[string][]byte
	modes  map[string]os.FileMode
	record []byte
}

// snapshot reads what dir holds of the files old lists, and the record.
func snapshot(dir string, old installRecord) priorFiles {
	p := priorFiles{files: map[string][]byte{}, modes: map[string]os.FileMode{}}
	for n := range old.Files {
		if b, err := os.ReadFile(filepath.Join(dir, n)); err == nil {
			p.files[n] = b
			if info, err := os.Stat(filepath.Join(dir, n)); err == nil {
				p.modes[n] = info.Mode().Perm()
			}
		}
	}
	p.record, _ = os.ReadFile(filepath.Join(dir, scriptRecord))
	return p
}

// restore puts dir back as p found it: this release's files that p did not hold
// are removed, and every file p held is written back.
func (p priorFiles) restore(dir string, e catalog.CatalogEntry) {
	for n := range e.Files {
		if _, ok := p.files[n]; !ok {
			_ = os.Remove(filepath.Join(dir, n))
		}
	}
	for n, b := range p.files {
		_ = writeAtomic(filepath.Join(dir, n), b, p.modes[n])
	}
	if p.record == nil {
		_ = os.Remove(filepath.Join(dir, scriptRecord))
	} else {
		_ = writeAtomic(filepath.Join(dir, scriptRecord), p.record, 0o600)
	}
}

// writeFiles puts e's files in dir, each through a temp file and a rename so the
// reloader never sees half a script, then the record. Files old lists that this
// release does not ship are removed, so an update does not leave a script the
// slot would go on running.
func writeFiles(dir string, e catalog.CatalogEntry, old installRecord) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	syncDir(filepath.Dir(dir))
	for n := range old.Files {
		if _, shipped := e.Files[n]; !shipped && filepath.Base(n) == n {
			if err := os.Remove(filepath.Join(dir, n)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	rec := installRecord{Version: version, Files: map[string]string{}}
	names := make([]string, 0, len(e.Files))
	for n := range e.Files {
		names = append(names, n)
	}
	sort.Strings(names)
	scripts := e.Scripts()
	for _, n := range names {
		mode := os.FileMode(0o600)
		if slices.Contains(scripts, n) {
			mode = 0o700
		}
		if err := writeAtomic(filepath.Join(dir, n), e.Files[n], mode); err != nil {
			return err
		}
		rec.Files[n] = sum(e.Files[n])
	}
	return writeRecord(dir, rec)
}

// writeRecord writes rec as dir's record.
func writeRecord(dir string, rec installRecord) error {
	b, _ := json.MarshalIndent(rec, "", "  ")
	return writeAtomic(filepath.Join(dir, scriptRecord), append(b, '\n'), 0o600)
}

// writeAtomic writes b to path through a CreateTemp'd file whose dot-prefixed
// name a slot ignores, synced before the rename: this also writes the install
// record, and a crash that empties THAT file wedges both install and remove on
// a folder neither can make sense of.
func writeAtomic(path string, b []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := fsutil.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	syncDir(filepath.Dir(path))
	return nil
}

// syncDir makes dir's entries durable, best-effort: the write it follows has
// already taken effect, so a refusal here is no failure to report.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

// removeFiles deletes what rec lists, the record, then dir when it is empty.
func removeFiles(dir string, rec installRecord) error {
	for n := range rec.Files {
		if filepath.Base(n) != n {
			continue // a record names files in its own folder, nothing else
		}
		if err := os.Remove(filepath.Join(dir, n)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if err := os.Remove(filepath.Join(dir, scriptRecord)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Remove(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// unrecorded is the files in dir that rec does not list: the user's.
func unrecorded(dir string, rec installRecord) []string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, d := range ents {
		n := d.Name()
		if n == scriptRecord {
			continue
		}
		if _, ok := rec.Files[n]; !ok {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

func scriptInstall(args []string, stdout, stderr io.Writer) int {
	cfgPath, name, _, code, ok := scriptFlags("install", args, stdout, stderr, true)
	if !ok {
		return code
	}
	fail := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "cortex script install: "+format+"\n", a...)
		return 1
	}
	e, err := findCatalogEntry(name)
	if err != nil {
		fmt.Fprintf(stderr, "cortex script install: %v\n", err)
		return 2
	}
	t, err := loadScriptTarget(cfgPath)
	if err == nil {
		err = praxisRefusal(t.cfg, t.path, t.statsURL)
	}
	if err != nil {
		return fail("%v", err)
	}
	dir := filepath.Join(t.root, e.Name)
	hadSlot := hasSlot(t.cfg, e.Name)
	// Read before the checks below: this GET can take 2s, so keep it out of the
	// window between the checks and the write. Only the hadSlot poll reads it.
	var baseline int64
	if hadSlot {
		baseline = edit.ReloadBaseline(context.Background(), t.statsURL)
	}
	state := stateOf(t, e)
	switch state {
	case stateInstalled:
		if _, ok := readRecord(dir); !ok {
			rec, _, _ := folderRecord(dir, e)
			if err := writeRecord(dir, installRecord{Version: version, Files: rec.Files}); err != nil {
				return fail("writing %s: %v", homeTilde(dir), err)
			}
		}
		fmt.Fprintf(stdout, "%s is already installed.\n", e.Name)
		return 0
	case stateModified:
		if _, ok := readRecord(dir); !ok {
			return fail("%s already exists and was not written by install (%s); move it out first",
				homeTilde(dir), strings.Join(unrecorded(dir, installRecord{}), ", "))
		}
		return fail("%s holds files that were edited since it was installed; run `%s` first", homeTilde(dir), scriptCmd("remove "+e.Name))
	}
	old, hadFolder, accounted := folderRecord(dir, e)
	if !accounted {
		return fail("%s already exists and was not written by install; move it out first", homeTilde(dir))
	}
	if extra := unrecorded(dir, old); len(extra) > 0 {
		return fail("%s holds files install did not write (%s); move them out first", homeTilde(dir), strings.Join(extra, ", "))
	}

	prior := snapshot(dir, old)
	wrote := time.Now()
	if err := writeFiles(dir, e, old); err != nil {
		prior.restore(dir, e)
		return fail("writing %s: %v", homeTilde(dir), err)
	}
	// undoFiles puts the folder back as install found it: gone, when install
	// created it, or holding the earlier release's files on an update.
	undoFiles := func() {
		if !hadFolder {
			rec, _ := readRecord(dir)
			_ = removeFiles(dir, rec)
			return
		}
		prior.restore(dir, e)
	}

	addedSlot := false
	if !hadSlot {
		res, err := writePluginConfig(context.Background(), edit.ConfigWrite{Path: t.path, StatsURL: t.statsURL, Changes: slotChanges(e, t.cfg)})
		if err != nil {
			undoFiles()
			return fail("%v", err)
		}
		switch res.Outcome {
		case edit.WriteReloadFailed, edit.WriteStatusUnreachable:
			undoFiles()
			return fail("Cortex did not take the slot, so %s was put back as it was:\n  %s", homeTilde(t.path), res.ReloadError)
		case edit.WriteReloadTimedOut:
			fmt.Fprintf(stdout, "Added the slot, but Cortex has not reported the reload yet; check with `%s`.\n", scriptCmd("list"))
			return 0
		}
		addedSlot = res.Outcome != edit.WriteUnchanged
		if res.Outcome == edit.WriteNotRunning {
			fmt.Fprintf(stdout, "Installed %s. Cortex is not running; the slot loads when it starts.%s\n", e.Name, portableScriptsHint())
			return 0
		}
	}

	if hadSlot && t.statsURL != "" {
		// No config write, so nothing has waited for the reload the new files
		// trigger; until it lands, the counts below are the old build's.
		pctx, cancel := context.WithTimeout(context.Background(), edit.LocalPollDeadline)
		res := edit.PollUntilReloaded(pctx, t.statsURL, wrote, baseline, "")
		cancel()
		if res.Status != edit.PollSuccess {
			undoFiles()
			return fail("Cortex did not reload %s, so its earlier files were put back: %s", e.Name, res.LastError)
		}
	}

	if t.apiURL != "" {
		want := len(e.Scripts())
		deadline := time.Now().Add(scriptLoadWait)
		var loaded, notStarted int
		var seen bool
		for {
			loaded, notStarted, seen = slotCounts(context.Background(), t.apiURL, e.Name)
			if seen && (loaded == want || notStarted > 0) {
				break
			}
			if time.Now().After(deadline) {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		if !seen || loaded != want || notStarted > 0 {
			why := fmt.Sprintf("%d of %d scripts started", loaded, want)
			if !seen {
				why = "Cortex runs no slot for it"
			}
			if addedSlot {
				if _, err := writePluginConfig(context.Background(), edit.ConfigWrite{Path: t.path, StatsURL: t.statsURL,
					Changes: []edit.ConfigChange{slotChange(e, true)}}); err != nil {
					fmt.Fprintf(stderr, "cortex script install: could not take the slot back out: %v\n", err)
				}
			}
			undoFiles()
			return fail("%s did not load: %s. The Cortex log says why; for a Python script, check that python3 runs.%s",
				e.Name, why, portableScriptsHint())
		}
	}
	verb := "Installed"
	if state == stateOutdated {
		verb = "Updated"
	}
	fmt.Fprintf(stdout, "%s %s: %s.\n", verb, e.Name, e.Description)
	return 0
}

func scriptRemove(args []string, stdout, stderr io.Writer) int {
	cfgPath, name, _, code, ok := scriptFlags("remove", args, stdout, stderr, true)
	if !ok {
		return code
	}
	fail := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "cortex script remove: "+format+"\n", a...)
		return 1
	}
	e, err := findCatalogEntry(name)
	if err != nil {
		fmt.Fprintf(stderr, "cortex script remove: %v\n", err)
		return 2
	}
	t, err := loadScriptTarget(cfgPath)
	if err == nil {
		err = praxisRefusal(t.cfg, t.path, t.statsURL)
	}
	if err != nil {
		return fail("%v", err)
	}
	dir := filepath.Join(t.root, e.Name)
	if stateOf(t, e) == stateNotInstalled {
		fmt.Fprintf(stdout, "%s is not installed.\n", e.Name)
		return 0
	}
	rec, _, _ := folderRecord(dir, e)
	if extra := unrecorded(dir, rec); len(extra) > 0 {
		return fail("%s holds files install did not write (%s); move them out first", homeTilde(dir), strings.Join(extra, ", "))
	}
	if hasSlot(t.cfg, e.Name) {
		res, err := writePluginConfig(context.Background(), edit.ConfigWrite{Path: t.path, StatsURL: t.statsURL,
			Changes: []edit.ConfigChange{slotChange(e, true)}})
		if err != nil {
			return fail("%v", err)
		}
		if res.Outcome == edit.WriteReloadFailed || res.Outcome == edit.WriteStatusUnreachable {
			return fail("Cortex did not take the change, so %s was put back as it was and nothing was removed:\n  %s", homeTilde(t.path), res.ReloadError)
		}
	}
	if err := removeFiles(dir, rec); err != nil {
		return fail("removing %s: %v", homeTilde(dir), err)
	}
	fmt.Fprintf(stdout, "Removed %s.\n", e.Name)
	return 0
}
