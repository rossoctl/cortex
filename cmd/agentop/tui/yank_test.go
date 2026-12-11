package tui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/lipgloss"

	"github.com/rossoctl/cortex/cmd/agentop/internal/testhome"
	"github.com/rossoctl/cortex/core/pipeline"
)

// #868: a yanked file has to be findable. os.TempDir() on macOS is
// /var/folders/<opaque>/T, so the old path ran 92 characters and nobody could
// retype it or guess where to look.
//
// The directory is under ~/.cortex, not /tmp: a fixed path in a world-writable
// directory cannot enforce its own mode (os.MkdirAll returns nil for an existing
// path whatever its owner), can be pre-created as a symlink that redirects where
// events land, and is squatted by whoever yanks first on a shared host. Pins the
// directory, the 0600 perms, and the absence of the redundant name prefix.
func TestYankEventToFileUsesPrivatePerUserDir(t *testing.T) {
	yankHome(t)
	p := yankOne(t)

	want := mustYankDir(t)
	if got := filepath.Dir(p); got != want {
		t.Errorf("yanked into %q, want %q", got, want)
	}
	base := filepath.Base(p)
	if strings.HasPrefix(base, "agentop-event-") {
		t.Errorf("filename %q still carries the agentop-event- prefix, which is "+
			"redundant inside %s", base, want)
	}
	if !strings.HasSuffix(base, ".json") {
		t.Errorf("filename %q lost its .json suffix", base)
	}

	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	// Load-bearing, not cosmetic: events carry identity subjects, raw LLM
	// completions and tool arguments.
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("perms %v, want 0600 — yanked events are operator-only", perm)
	}

	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var back pipeline.SessionEvent
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatalf("yanked file is not valid JSON: %v", err)
	}
	if back.Host != "api.example.com" {
		t.Errorf("round-tripped Host = %q, want api.example.com", back.Host)
	}
}

// The timestamp is only second-granular, so the random tail is what stops a
// second yank in the same second from silently clobbering the first. Guards
// against "simplifying" to a stable filename.
func TestYankEventToFileTwiceSameSecondDistinct(t *testing.T) {
	yankHome(t)
	p1 := yankOne(t)
	p2 := yankOne(t)

	if p1 == p2 {
		t.Fatalf("two yanks produced the same path %q — the second overwrote "+
			"the first", p1)
	}
	for _, p := range []string{p1, p2} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%q does not exist: %v", p, err)
		}
	}
}

// The other half of #868: the path used to vanish after flashDuration, before a
// user could copy it. Pressing `y` now leaves it up until the next keypress.
func TestYankFlashIsStickyUntilKeypress(t *testing.T) {
	yankHome(t)
	m := newTestDetailModel(t)

	if cmd := m.handleKey(keyRune('y')); cmd != nil {
		t.Log("y returned a command; what matters is the footer below")
	}
	path := strings.TrimPrefix(m.flash, "yanked → ")
	t.Cleanup(func() { os.Remove(path) })
	if !strings.Contains(m.flash, "yanked → ") {
		t.Fatalf("y did not flash a yank message, got %q", m.flash)
	}
	if !strings.Contains(m.footerView(), mustYankDir(t)) {
		t.Fatal("the yanked path is not rendered in the footer")
	}

	// Past the point where a timed flash would have expired. flashUntil is left
	// zero by setStickyFlash, so this is already long past.
	if !m.flashSticky {
		t.Error("yank flash is not sticky")
	}
	if !strings.Contains(m.footerView(), mustYankDir(t)) {
		t.Error("the path stopped rendering despite being sticky — a user who " +
			"looked away has lost it again (#868)")
	}

	// Any key dismisses it.
	m.handleKey(keyRune('j'))
	if m.flashSticky {
		t.Error("a keypress did not clear the sticky flag")
	}
	if strings.Contains(m.footerView(), mustYankDir(t)) {
		t.Error("the notice survived a keypress")
	}
}

// A note other than a yank's lasts flashDuration.
func TestNonYankFlashStillExpires(t *testing.T) {
	m := newTestDetailModel(t)

	m.setFlash("hot-reload succeeded")
	if m.flashSticky {
		t.Fatal("setFlash produced a sticky flash")
	}
	if !strings.Contains(m.footerView(), "hot-reload succeeded") {
		t.Fatal("flash not rendered while live")
	}

	// Expire it the way the 1Hz tick would observe.
	m.flashUntil = time.Now().Add(-time.Second)
	if strings.Contains(m.footerView(), "hot-reload succeeded") {
		t.Error("a timed flash outlived flashUntil")
	}
}

// The latest notice replaces a sticky one, stickiness and all.
func TestTimedFlashClearsStickiness(t *testing.T) {
	yankHome(t)
	m := newTestDetailModel(t)
	m.setStickyFlash("yanked → /Users/you/.cortex/agentop-events/20260910-223650-80907711.json")
	m.setFlash("renamed to scratch")

	if m.flashSticky {
		t.Error("a timed flash inherited the previous flash's stickiness")
	}
	m.flashUntil = time.Now().Add(-time.Second)
	if strings.Contains(m.footerView(), "renamed to scratch") {
		t.Error("the timed flash did not expire")
	}
}

// Yank must work when the directory already exists, which is every run after the
// first. Pre-created at 0700 — the mode yank itself uses. (An earlier version of
// this test pre-created it at 0755 to document that MkdirAll does not tighten an
// existing directory; that is now refused outright, and TestYankRefusesALooseModeDir
// covers it.)
func TestYankEventToFileWithPreExistingDir(t *testing.T) {
	yankHome(t)
	dir := mustYankDir(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	p := yankOne(t)

	if got := filepath.Dir(p); got != dir {
		t.Errorf("yanked into %q, want %q", got, dir)
	}
	// The file's own mode is what protects the contents.
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("file perms %v, want 0600", perm)
	}
}

// A timed flash landing shortly before a yank must not keep the yanked path on
// screen after the dismissing keypress. setStickyFlash leaves flashSticky true
// and footerView's other arm reads flashUntil, so a deadline still in the future
// would outlive the dismissal. The other tests cannot catch this: they start from
// a zero-valued model, where that arm is already in the past.
func TestStickyFlash_ClearsAStaleDeadline(t *testing.T) {
	m := newTestDetailModel(t)

	m.setFlash("hot-reload succeeded") // flashUntil = now + flashDuration
	m.setStickyFlash("yanked → /Users/you/.cortex/agentop-events/20260910-223650-80907711.json")
	if !m.flashUntil.IsZero() {
		t.Error("setStickyFlash left a stale flashUntil")
	}

	m.handleKey(keyRune('j')) // clears flashSticky
	if strings.Contains(m.footerView(), "yanked") {
		t.Error("the yanked path outlived the dismissing keypress, on the " +
			"previous timed flash's deadline")
	}
}

// yankDir's error path must stay readable. An unset $HOME is the reachable case
// (os.UserHomeDir returns a non-nil "$HOME is not defined" error, so %w is fine);
// the home == "" && err == nil case is defensive and not reachable here, which is
// exactly why folding the two conditions together hid a "%!w(<nil>)" message
// nobody would ever see until they did. This asserts the reachable path reads
// well; the unreachable one is kept legible by construction, not by a test.
func TestYankDir_UnsetHomeGivesAReadableError(t *testing.T) {
	testhome.Set(t, "")

	_, err := yankDir()
	if err == nil {
		t.Skip("this platform resolved a home directory without $HOME")
	}
	if strings.Contains(err.Error(), "%!w") {
		t.Errorf("error message is mangled by a nil wrap: %v", err)
	}
	if !strings.Contains(err.Error(), "home directory") {
		t.Errorf("error does not say what went wrong: %v", err)
	}
}

// The must-fix: ~/.cortex is not guaranteed to be 0700 — agentop never creates it,
// so its mode is whatever an installer or the user left. At 0755, MkdirAll neither
// tightens the mode nor refuses to follow an agentop-events symlink, and the event —
// identity subjects, raw LLM completions, tool arguments — lands in whichever
// directory the symlink points at.
func TestYankRefusesASymlinkedDir(t *testing.T) {
	home := yankHome(t)
	if err := os.MkdirAll(filepath.Join(home, ".cortex"), 0o755); err != nil {
		t.Fatal(err)
	}
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(home, ".cortex", "agentop-events")); err != nil {
		t.Fatal(err)
	}

	if _, err := yankEventToFile(sampleEvent()); err == nil {
		t.Error("wrote through a symlink; a local user can redirect session events")
	}
	if ents, _ := os.ReadDir(elsewhere); len(ents) != 0 {
		t.Errorf("%d event file(s) landed in the symlink target", len(ents))
	}
}

// A pre-existing world-readable directory agentop owns is TIGHTENED, not refused.
// That matches writeBuiltinConfig in cmd/cortex/local.go, which chmods
// ~/.cortex to 0700 after MkdirAll for this same reason — self-healing beats
// handing the user a chmod to run by hand.
func TestYankTightensALooseModeDir(t *testing.T) {
	home := yankHome(t)
	cortex := filepath.Join(home, ".cortex")
	events := filepath.Join(cortex, "agentop-events")
	if err := os.MkdirAll(events, 0o755); err != nil {
		t.Fatal(err)
	}
	// MkdirAll only sets the mode on directories it creates, so force both.
	for _, d := range []string{cortex, events} {
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := yankEventToFile(sampleEvent()); err != nil {
		t.Fatalf("refused instead of tightening: %v", err)
	}

	// Both levels, not just the leaf: a loose ~/.cortex exposes the subtree.
	for _, d := range []string{cortex, events} {
		fi, err := os.Stat(d)
		if err != nil {
			t.Fatal(err)
		}
		if perm := fi.Mode().Perm(); perm&0o077 != 0 {
			t.Errorf("%s left at %v; group/world access still open", d, perm)
		}
	}
}

// The reported symptom: on a ~72-column terminal the footer read
//
//	● connected  0.0 events/sec   yanked → /Users/person/.cortex/agentop-
//
// and the filename — the part you retype — was off the right edge. A sticky flash
// now gets the whole line from column 0, and truncates from the LEFT so the tail
// survives.
//
// Widths are measured with lipgloss.Width, not len: "…" and "→" are multi-byte, so
// a byte count overstates the columns used.
//
// From 60 columns: the bar keeps [?] keys [q] quit and the connection state before the
// flash, so at 40 the flash has 3 columns (see footerView).
func TestStickyFlash_FitsANarrowFooter(t *testing.T) {
	const path = "/Users/someone/.cortex/agentop-events/20260910-223650-80907711.json"

	// At 100 columns the line fits alone but not beside the connection state.
	for _, width := range []int{60, 72, 80, 100, 120} {
		m := newTestDetailModel(t)
		m.width = width
		m.connState = connStateInfo{phase: connOpen}
		m.setStickyFlash("yanked → " + path)

		line := m.footerView()
		if got := lipgloss.Width(line); got > width {
			t.Errorf("width %d: footer is %d columns, overflowing by %d: %q",
				width, got, got-width, line)
		}
		// The filename must survive every truncation — it is what the user types —
		// and the connection state stays beside it.
		if !strings.Contains(line, "80907711.json") || !strings.Contains(line, "● connected") {
			t.Errorf("width %d: filename or connection state cut away: %q", width, line)
		}
	}
}

// #8: a yank failure carries the chmod guidance that fixes it, so it must persist
// like the success case rather than vanishing after flashDuration.
func TestYankFailure_IsAlsoSticky(t *testing.T) {
	home := yankHome(t)
	// A symlink, not a loose mode: loose modes are now tightened in place, so a
	// symlink is the remaining hard refusal — and there is no chmod out of it.
	if err := os.Symlink(t.TempDir(), filepath.Join(home, ".cortex")); err != nil {
		t.Fatal(err)
	}
	m := newTestDetailModel(t)

	m.handleKey(keyRune('y'))

	if !strings.Contains(m.flash, "yank failed") {
		t.Fatalf("expected a failure flash, got %q", m.flash)
	}
	if !m.flashSticky {
		t.Error("the failure notice is timed, so the chmod guidance disappears " +
			"in three seconds while a success would persist")
	}
	if !strings.Contains(m.flash, "symlink") {
		t.Errorf("failure flash does not say what is wrong: %q", m.flash)
	}
}

// #7: the wide-rune fixture whose absence let the column/rune confusion ship.
// fitFlashLine budgets in display columns; slicing by rune index instead made a
// CJK path asked to fit 40 columns render 55, since each kept rune was 2 wide.
// An error's middle cut, fitFlashMiddle, is held to the same bound.
func TestStickyFlash_FitsWithWideRunes(t *testing.T) {
	paths := map[string]string{
		"cjk":   "yanked → /Users/u/.cortex/agentop-events/日本語日本語日本語日本語-1234567890.json",
		"emoji": "yanked → /Users/u/.cortex/agentop-events/🎉🎉🎉🎉🎉-1234567890.json",
		"mixed": "yanked → /Users/u/.cortex/agentop-events/日本語-🎉-20260910-80907711.json",
	}
	for name, path := range paths {
		// Includes degenerate widths: the ellipsis alone is already 1 column.
		for _, width := range []int{1, 2, 10, 40, 60, 72, 200} {
			for _, show := range []func(*model, string){(*model).setStickyFlash, (*model).fail} {
				m := newTestDetailModel(t)
				m.width = width
				show(m, path)

				line := m.footerView()
				if got := lipgloss.Width(line); got > width {
					t.Errorf("%s at width %d: %d columns, overflowing by %d: %q",
						name, width, got, got-width, line)
				}
			}
		}
	}
}

// The takeover applies to sticky flashes only. A timed flash keeps the
// connection state and rate beside it: none of its notes is a path the user is
// about to retype. At 80 columns, because a cut drops a timed flash first, and
// at 72 the bar has no room for this one.
func TestTimedFlash_KeepsTheStatusPrefix(t *testing.T) {
	m := newTestDetailModel(t)
	m.width = 80
	m.setFlash("hot-reload succeeded")

	line := m.footerView()
	if !strings.Contains(line, "events/sec") {
		t.Errorf("a timed flash lost the status prefix: %q", line)
	}
	if !strings.Contains(line, "hot-reload succeeded") {
		t.Errorf("a timed flash lost its message: %q", line)
	}
}

// yankHome redirects $HOME at a per-test temp directory, so nothing in this file
// touches the developer's real ~/.cortex.
//
// This is not tidiness. yankDir() resolves os.UserHomeDir(), so without it every
// test here wrote into the real home — and TestYankEventToFileWithPreExistingDir
// created ~/.cortex/agentop-events at 0755 on a machine where it did not yet exist.
// os.MkdirAll does not tighten an existing directory, so every subsequent REAL
// yank then wrote into a 0755 directory, silently voiding the 0700 guarantee the
// README, yankDir's doc comment and that test's own name all assert. Permanent,
// invisible, and only on a fresh machine — which is how it survived review.
//
// Call this first in every test that reaches yankDir, directly or through a
// helper. t.Setenv is incompatible with t.Parallel(); nothing here is parallel.
func yankHome(t *testing.T) string {
	t.Helper()
	// One directory, both variables: os.UserHomeDir reads USERPROFILE on Windows
	// and HOME elsewhere, and two separate t.TempDir() calls would make the two
	// disagree — so a test would exercise a different home depending on platform.
	dir := t.TempDir()
	testhome.Set(t, dir)
	return dir
}

// mustYankDir resolves the yank directory or fails the test.
func mustYankDir(t *testing.T) string {
	t.Helper()
	d, err := yankDir()
	if err != nil {
		t.Fatalf("yankDir: %v", err)
	}
	return d
}

// yankOne writes one event via the real code path and schedules cleanup.
func yankOne(t *testing.T) string {
	t.Helper()
	p, err := yankEventToFile(sampleEvent())
	if err != nil {
		t.Fatalf("yankEventToFile: %v", err)
	}
	t.Cleanup(func() { os.Remove(p) })
	return p
}

func sampleEvent() *pipeline.SessionEvent {
	return &pipeline.SessionEvent{
		At:        time.Now(),
		Direction: pipeline.Outbound,
		Phase:     pipeline.SessionRequest,
		Host:      "api.example.com",
	}
}

// newTestDetailModel is a model sitting on the detail pane with an event
// focused, which is the only state where `y` yanks.
func newTestDetailModel(t *testing.T) *model {
	t.Helper()
	e := sampleEvent()
	m := &model{
		pane:        paneDetail,
		detailEvent: e,
		detailRow:   eventRow{event: e},
		width:       200,
		height:      40,
		bodyHeight:  12,
	}
	return m
}

// TestYankPortable_ChangesNothingAboveThePortableDirectory is clawgenti's must-fix on
// #2477: in portable mode checkYankDir walked from $HOME to the portable directory and
// chmodded every 0755 directory on the way, the user's own project folders included, and
// for a directory outside $HOME it climbed through ".." (as root, to /). It now checks
// from the portable directory down, so nothing above it changes, inside $HOME or outside.
func TestYankPortable_ChangesNothingAboveThePortableDirectory(t *testing.T) {
	t.Cleanup(func() { SetStateDir("") })
	for _, c := range []struct {
		name  string
		under func(base string) string // where the project sits
	}{
		{"outside $HOME", func(base string) string { return filepath.Join(base, "srv", "proj") }},
		{"under $HOME", func(base string) string { return filepath.Join(base, "home", "u", "work", "proj") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			base := t.TempDir()
			home := filepath.Join(base, "home", "u")
			proj := c.under(base)
			pdir := filepath.Join(proj, ".cortex-portable")
			if err := os.MkdirAll(home, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(pdir, 0o700); err != nil {
				t.Fatal(err)
			}
			// Every directory above the portable one is an ordinary 0755 directory.
			var above []string
			for d := proj; d != filepath.Dir(base); d = filepath.Dir(d) {
				if err := os.Chmod(d, 0o755); err != nil {
					t.Fatal(err)
				}
				above = append(above, d)
			}
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			SetStateDir(pdir)

			path, err := yankEventToFile(sampleEvent())
			if err != nil {
				t.Fatalf("yank in portable mode: %v", err)
			}
			if !strings.HasPrefix(path, pdir+string(filepath.Separator)) {
				t.Errorf("yanked to %s, outside the portable directory %s", path, pdir)
			}
			for _, d := range above {
				fi, err := os.Stat(d)
				if err != nil {
					t.Fatal(err)
				}
				if got := fi.Mode().Perm(); got != 0o755 {
					t.Errorf("%s went from 0755 to %v: the yank changed a directory above the portable one", d, got)
				}
			}
		})
	}
}

// TestSetStateDir_HelpNamesWhereYWrites: the help overlay's `y` line names the portable
// directory once SetStateDir points there, and ~/.cortex again after (clawgenti on #2477).
func TestSetStateDir_HelpNamesWhereYWrites(t *testing.T) {
	t.Cleanup(func() { SetStateDir("") })
	desc := func() string {
		for _, b := range paneKeys[paneDetail].bindings {
			if b.keys == "y" {
				return b.desc
			}
		}
		return ""
	}
	SetStateDir("/work/.cortex-portable")
	if got := desc(); !strings.Contains(got, filepath.Join("/work/.cortex-portable", "agentop-events")) {
		t.Errorf("portable: y's help reads %q", got)
	}
	SetStateDir("")
	if got := desc(); got != yankHelpText {
		t.Errorf("after SetStateDir(\"\"): y's help reads %q, want %q", got, yankHelpText)
	}
}

// TestSetServerCommand_HintsNameThePortableCommand (clawgenti on #2477): the viewer's server
// hints name the command a portable user runs, and `cortex server` again after.
func TestSetServerCommand_HintsNameThePortableCommand(t *testing.T) {
	t.Cleanup(func() { SetServerCommand("") })
	m := localConnected(t, sessionAPIStub(t).URL)
	m.localEndpoint, m.localConfigPath, m.localStatsURL = m.client.Endpoint(), "/x/config.yaml", "http://127.0.0.1:47602"
	SetServerCommand("cortex --portable server")
	if got := m.serverKeyRefusal(otherAgents); !strings.Contains(got, "cortex --portable server use <server> --agent <agent>") {
		t.Errorf("portable: the hint reads %q", got)
	}
	SetServerCommand("")
	if got := m.serverKeyRefusal(otherAgents); !strings.Contains(got, "with cortex server use <server>") {
		t.Errorf("after SetServerCommand(\"\"): the hint reads %q", got)
	}
	// Not attached, with an install: the hint is unchanged, since cortex server edits the
	// config that applies anyway (clawgenti on #2477).
	m.localConfigPath = ""
	if got := m.serverKeyRefusal(otherAgents); !strings.HasPrefix(got, "Other pools") || !strings.Contains(got, "with cortex server use <server>") {
		t.Errorf("an install, not attached: the hint reads %q", got)
	}
	// A portable Cortex borrowed from another directory: the hint says to run it there
	// (CodeRabbit on #2477).
	t.Cleanup(func() { SetServerBorrowed(false) })
	SetServerCommand("cortex --portable server")
	SetServerBorrowed(true)
	if got := m.serverKeyRefusal(otherAgents); !strings.Contains(got, "started in another directory") {
		t.Errorf("borrowed: the hint reads %q", got)
	}
}

// TestCheckStateDirLinks (CodeRabbit on #2478): in portable mode a nickname is not saved through
// a symlinked portable directory or a symlinked lock, which SetNickname would follow and create
// outside the directory. A missing lock is fine, and ~/.cortex is not checked, as before.
func TestCheckStateDirLinks(t *testing.T) {
	t.Cleanup(func() { SetStateDir("") })
	base := t.TempDir()
	pdir := filepath.Join(base, ".cortex-portable")
	if err := os.MkdirAll(pdir, 0o700); err != nil {
		t.Fatal(err)
	}
	meta := filepath.Join(pdir, "session-metadata.json")
	lock := filepath.Join(pdir, ".session-metadata.json.lock")

	SetStateDir("")
	if err := checkStateDirLinks(meta); err != nil {
		t.Errorf("not portable: %v", err)
	}
	SetStateDir(pdir)
	if err := checkStateDirLinks(meta); err != nil {
		t.Errorf("no lock yet: %v", err)
	}
	if err := os.Symlink(filepath.Join(base, "outside.lock"), lock); err != nil {
		t.Fatal(err)
	}
	if err := checkStateDirLinks(meta); err == nil {
		t.Error("a symlinked lock was accepted")
	}
	link := filepath.Join(base, "linked-portable")
	if err := os.Symlink(pdir, link); err != nil {
		t.Fatal(err)
	}
	SetStateDir(link)
	if err := checkStateDirLinks(filepath.Join(link, "session-metadata.json")); err == nil {
		t.Error("a symlinked portable directory was accepted")
	}
}
