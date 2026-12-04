package tui

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/rossoctl/cortex/core/observe/claude"
	"github.com/rossoctl/cortex/core/session"
)

// `r` on the sessions pane names the highlighted session; Enter saves through the seam and the
// title shows the nickname; an empty name clears it; Esc keeps the old one.
func TestRenameSession(t *testing.T) {
	m := newSessionsModelForTest(t, "s1")
	var saved []string
	orig := saveNickname
	t.Cleanup(func() { saveNickname = orig })
	saveNickname = func(id, name string) error { saved = append(saved, id+"="+name); return nil }

	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	if m.renameID != "s1" {
		t.Fatalf("r did not open the prompt: renameID %q", m.renameID)
	}
	for _, r := range "my build" {
		m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	pressEnter(t, m)
	if m.renameID != "" || len(saved) != 1 || saved[0] != "s1=my build" || m.sessionTitleFor("s1", "served") != "my build" {
		t.Fatalf("after enter: saved %v, title %q", saved, m.sessionTitleFor("s1", "served"))
	}
	// Esc keeps the name.
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
	m.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
	if len(saved) != 1 || m.sessionTitleFor("s1", "served") != "my build" {
		t.Errorf("esc: saved %v, title %q", saved, m.sessionTitleFor("s1", "served"))
	}
	// An empty name clears it.
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	m.renameInput.SetValue("  ")
	pressEnter(t, m)
	if len(saved) != 2 || saved[1] != "s1=" || m.sessionTitleFor("s1", "served") != "served" {
		t.Errorf("clear: saved %v, title %q", saved, m.sessionTitleFor("s1", "served"))
	}
	// A failed save is reported, and the name is not shown.
	saveNickname = func(string, string) error { return errors.New("disk full") }
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	m.renameInput.SetValue("nope")
	pressEnter(t, m)
	if m.sessionTitleFor("s1", "served") == "nope" || m.flash == "" {
		t.Errorf("a failed save: title %q, flash %q", m.sessionTitleFor("s1", "served"), m.flash)
	}
}

// pressEnter presses Enter in the rename prompt and delivers the save's message, as the program
// would once the command has run.
func pressEnter(t *testing.T, m *model) {
	t.Helper()
	cmd := m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("Enter returned no save command")
	}
	m.Update(cmd())
}

// From the review of #2157 (rename.go:48): the save takes the metadata lock, which a harvest
// holds for its whole scan, so it runs in a command, not on the UI goroutine. The title shows
// the name once the save's message arrives.
func TestRenameSavesOffTheUIGoroutine(t *testing.T) {
	m := newSessionsModelForTest(t, "s1")
	orig := saveNickname
	t.Cleanup(func() { saveNickname = orig })
	called := false
	saveNickname = func(string, string) error { called = true; return nil }
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	m.renameInput.SetValue("later")
	cmd := m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	if called || cmd == nil || m.renameID != "" {
		t.Fatalf("Enter: saved on the UI goroutine %v, command %v, prompt %q", called, cmd != nil, m.renameID)
	}
	if m.sessionTitleFor("s1", "served") == "later" {
		t.Error("the name was shown before it was saved")
	}
	m.Update(cmd())
	if !called || m.sessionTitleFor("s1", "served") != "later" {
		t.Errorf("after the save: called %v, title %q", called, m.sessionTitleFor("s1", "served"))
	}
}

// A harvest that started before a rename or a clear carries the old nickname; the viewer keeps
// its own for a session it knows, and takes a harvest's only for one it does not.
func TestAStaleHarvestKeepsTheRename(t *testing.T) {
	m := newSessionsModelForTest(t, "s1")
	m.sessionsData = map[string]SessionMetadata{"s1": {Title: "t", Nickname: "B"}, "s2": {Title: "t2"}}
	m.Update(harvestedMsg{meta: map[string]SessionMetadata{
		"s1": {Title: "fresh", Nickname: "A"},
		"s2": {Title: "t2", Nickname: "stale"},
		"s3": {Title: "t3", Nickname: "from disk"},
	}})
	if got := m.sessionsData["s1"]; got.Nickname != "B" || got.Title != "fresh" {
		t.Errorf("s1 = %+v, want the viewer's nickname B with the harvest's title", got)
	}
	if got := m.sessionsData["s2"].Nickname; got != "" {
		t.Errorf("s2 nickname = %q, want the viewer's (cleared)", got)
	}
	if got := m.sessionsData["s3"].Nickname; got != "from disk" {
		t.Errorf("s3 nickname = %q, want the harvest's for a session the viewer did not know", got)
	}
}

// The prompt is drawn on Sessions only: a pane change that came from a message closes it, so the
// next key acts on the new pane instead of typing into a hidden box.
func TestRenamePromptClosesWhenThePaneChanges(t *testing.T) {
	m := newSessionsModelForTest(t, "s1")
	orig := saveNickname
	t.Cleanup(func() { saveNickname = orig })
	saveNickname = func(string, string) error { t.Error("saved a nickname from a hidden prompt"); return nil }
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	m.pane = paneAgents // as agentRowsLoadedMsg does
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	if m.renameID != "" {
		t.Errorf("the prompt is still open on another pane: renameID %q", m.renameID)
	}
}

// `r` works on Sessions even when the Events pane's column picker flag was left set.
func TestRenameWithALeftoverColumnPicker(t *testing.T) {
	m := newSessionsModelForTest(t, "s1")
	m.colPicker = true
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	if m.renameID != "s1" {
		t.Errorf("r did not open the prompt: renameID %q", m.renameID)
	}
}

// newSessionsModelForTest is a model on the sessions pane showing the given sessions.
func newSessionsModelForTest(t *testing.T, ids ...string) *model {
	t.Helper()
	m := &model{pane: paneSessions, previousPane: paneNone, pipelineReturnPane: paneNone, width: 120, height: 40}
	m.searchInput = newSearchInput()
	m.sessionsTbl = newSessionsTable()
	for _, id := range ids {
		m.sessions = append(m.sessions, session.SessionSummary{ID: id, Title: "served"})
	}
	m.rebuildSessionsTable()
	if m.selectedSessionID() != ids[0] {
		t.Fatalf("selected %q, want %q", m.selectedSessionID(), ids[0])
	}
	return m
}

// From the hostile review of b038666c: Enter twice before the first save lands. The prompt shows
// the pending name, the saves run one at a time and write the latest name whatever order their
// commands run in, and quitting waits for a save in flight, or says it gave up.
func TestRenameTwiceBeforeTheSaveLands(t *testing.T) {
	m := newSessionsModelForTest(t, "s1")
	orig := saveNickname
	t.Cleanup(func() { saveNickname = orig })
	var saved []string
	saveNickname = func(id, name string) error { saved = append(saved, name); return nil }

	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	m.renameInput.SetValue("first")
	cmd1 := m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	if got := m.renameInput.Value(); got != "first" {
		t.Errorf("the prompt shows %q, want the pending name", got)
	}
	m.renameInput.SetValue("second")
	cmd2 := m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	// The second command runs first, then the first.
	msg2, msg1 := cmd2(), cmd1()
	if len(saved) != 1 || saved[0] != "second" || msg1 != nil {
		t.Fatalf("saved %v, first command's message %v: want one save of the latest name", saved, msg1)
	}
	m.Update(msg2)
	if got := m.sessionTitleFor("s1", "served"); got != "second" {
		t.Errorf("title %q, want second", got)
	}
	// A late message from an older save does not undo the newer one.
	m.nicknameSaved(nicknameSavedMsg{id: "s1", name: "first", seq: 0})
	if got := m.sessionTitleFor("s1", "served"); got != "second" {
		t.Errorf("after a stale message: title %q", got)
	}
	if !m.saves.wait(time.Second) {
		t.Error("wait with no save in flight timed out")
	}

	// A save stuck on the lock: quitting waits, then gives up.
	release := make(chan struct{})
	saveNickname = func(string, string) error { <-release; return nil }
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	m.renameInput.SetValue("third")
	cmd3 := m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	done := make(chan tea.Msg)
	go func() { done <- cmd3() }()
	if m.saves.wait(50 * time.Millisecond) {
		t.Error("wait returned while a save was stuck")
	}
	close(release)
	<-done
	if !m.saves.wait(time.Second) {
		t.Error("wait timed out after the save finished")
	}
}

// From the review of #2173: a failed save changes nothing in the file, so its message, arriving
// first, does not hide an earlier success; and a failure the viewer never showed (it had quit)
// is kept for Run to report.
func TestRenameFailuresAfterSuccessAndAfterQuit(t *testing.T) {
	m := newSessionsModelForTest(t, "s1")
	orig := saveNickname
	t.Cleanup(func() { saveNickname = orig })
	fail := false
	saveNickname = func(string, string) error {
		if fail {
			return errors.New("locked")
		}
		return nil
	}
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	m.renameInput.SetValue("good")
	msgA := m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})() // seq 1, saved
	fail = true
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	m.renameInput.SetValue("bad")
	msgB := m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})() // seq 2, failed
	m.Update(msgB)
	m.Update(msgA)
	if got := m.sessionTitleFor("s1", "served"); got != "good" {
		t.Errorf("title %q, want the saved name", got)
	}
	if u := m.saves.unreported(); len(u) != 0 {
		t.Errorf("a flashed failure is still unreported: %q", u)
	}
	// A failure older than a success already shown is not flashed: the file holds the new name.
	fail = true
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	m.renameInput.SetValue("older")
	msgC := m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})() // seq 3, failed
	fail = false
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	m.renameInput.SetValue("newer")
	msgD := m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})() // seq 4, saved
	m.flash = ""
	m.Update(msgD)
	m.Update(msgC)
	if got := m.sessionTitleFor("s1", "served"); got != "newer" || strings.Contains(m.flash, "failed") {
		t.Errorf("title %q, flash %q: want newer, and no failure flash", got, m.flash)
	}
	// A failure whose message never arrives (the viewer quit) is reported after.
	fail = true
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	m.renameInput.SetValue("lost")
	_ = m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})()
	if u := m.saves.unreported(); len(u) != 1 || !strings.Contains(u[0], "lost") || !strings.Contains(u[0], "locked") {
		t.Errorf("unreported = %q, want the lost rename", u)
	}
}

// The nickname is stored beside the harvested entry, which keeps its title; clearing one the
// file does not hold makes no entry. No harvest runs here: keepNicknames, in core/observe/claude,
// is what carries the nickname across one.
func TestSetNicknameKeepsTheHarvestedTitle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session-metadata.json")
	if err := claude.SaveMetadata(path, map[string]claude.SessionMetadata{"s1": {Title: "harvested"}}); err != nil {
		t.Fatal(err)
	}
	if err := claude.SetNickname(path, "s1", "  mine  "); err != nil {
		t.Fatal(err)
	}
	meta, err := claude.ReadMetadata(path)
	if err != nil || meta["s1"].Nickname != "mine" || meta["s1"].Title != "harvested" {
		t.Fatalf("after set: %+v, %v", meta["s1"], err)
	}
	if err := claude.SetNickname(path, "s2", ""); err != nil { // clearing an unknown one: no entry
		t.Fatal(err)
	}
	if meta, _ = claude.ReadMetadata(path); len(meta) != 1 {
		t.Errorf("clearing an unknown session made an entry: %+v", meta)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}

// TestRename_NoRenameRefusesAndSavesNothing. A nickname is saved to
// ~/.cortex/session-metadata.json by the TUI itself (saveNickname), not through Save or
// Harvest, so portable mode turns `r` off by name (RunOptions.NoRename).
func TestRename_NoRenameRefusesAndSavesNothing(t *testing.T) {
	m := newSessionsModelForTest(t, "s1")
	var saved []string
	orig := saveNickname
	t.Cleanup(func() { saveNickname = orig })
	saveNickname = func(id, name string) error { saved = append(saved, id+"="+name); return nil }
	m.noRename = "rename is off here"

	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	if m.renameID != "" {
		t.Fatalf("r opened the rename prompt although NoRename was set (renameID %q)", m.renameID)
	}
	if m.flash != "rename is off here" {
		t.Errorf("flash = %q, want the NoRename reason", m.flash)
	}
	pressEnter(t, m)
	if len(saved) != 0 {
		t.Errorf("a nickname was saved although NoRename was set: %v", saved)
	}
}
