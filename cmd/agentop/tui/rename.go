package tui

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/rossoctl/cortex/core/observe/claude"
	"github.com/rossoctl/cortex/core/portable"
)

// SESSION NICKNAMES. `r` on the sessions pane opens a prompt over the table, filled with the
// session's nickname; Enter saves what it holds, an empty name clears it, Esc keeps the old one.
// The nickname is stored in ~/.cortex/session-metadata.json beside the harvested title
// (claude.SetNickname), wins over it and over the served title (sessionTitleFor), and survives
// a re-harvest. It is local: nothing sends it anywhere.

// saveNickname writes a nickname; a test seam, so a test never writes the real file.
var saveNickname = func(id, name string) error {
	path, err := SessionMetadataPath()
	if err != nil {
		return err
	}
	if err := checkStateDirLinks(path); err != nil {
		return err
	}
	return claude.SetNickname(path, id, name)
}

// checkStateDirLinks refuses to save a nickname in a portable directory (SetStateDir) through
// a symlink: the directory itself, or the lock SetNickname opens beside the file, which it
// creates with O_CREATE and so would follow to a file anywhere (CodeRabbit on #2478). Missing
// is fine: SetNickname creates the lock. Nothing to check with ~/.cortex, as before.
func checkStateDirLinks(path string) error {
	if stateDir == "" {
		return nil
	}
	lock := filepath.Join(filepath.Dir(path), portable.SessionMetadataLockFile)
	for _, p := range []string{stateDir, lock} {
		fi, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) && p == lock {
			continue
		}
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symlink; refusing to save a nickname through it", p)
		}
	}
	return nil
}

// openRename opens the rename prompt for session id.
func (m *model) openRename(id string) {
	ti := textinput.New()
	ti.Prompt = "rename: "
	ti.Placeholder = "a name for this session (empty clears it)"
	ti.CharLimit = claude.MaxTitleLen
	name := m.sessionsData[id].Nickname
	if p, ok := m.saves.pendingName(id); ok {
		name = p // asked for and still being saved: the name the person last gave
	}
	ti.SetValue(name)
	ti.CursorEnd()
	ti.Focus()
	m.renameInput, m.renameID = ti, id
}

// renameKey handles a key while the rename prompt is open.
func (m *model) renameKey(msg tea.KeyMsg) tea.Cmd {
	switch msg.Type {
	case tea.KeyEsc:
		m.renameID = ""
		return nil
	case tea.KeyEnter:
		id, name := m.renameID, strings.TrimSpace(m.renameInput.Value())
		m.renameID = ""
		// Off the UI goroutine: the save takes the metadata lock, which a harvest holds for its
		// whole scan (the viewer's own startup harvest, ~0.7 s on a large ~/.claude, or another
		// process's, up to the lock's 30 s), and the frame must not freeze while it waits.
		if m.saves == nil {
			m.saves = &nicknameSaves{pending: map[string]string{}}
		}
		return m.saves.save(id, name)
	}
	var cmd tea.Cmd
	m.renameInput, cmd = m.renameInput.Update(msg)
	return cmd
}

// nicknameSavedMsg is a save's outcome: the name is shown once it is in the file. seq is the
// save's place in the order the file was written.
type nicknameSavedMsg struct {
	id, name string
	err      error
	seq      int
}

// nicknameSaves runs the saves one at a time, and each writes the LATEST name asked for its
// session, so Enter pressed twice before the first save lands ends with the second name in the
// file, whatever order the commands run in. wg lets the viewer wait for them on quit.
type nicknameSaves struct {
	saveMu sync.Mutex // held across a save
	mu     sync.Mutex // guards pending and seq; never held across a save
	// pending is the name asked for each session and not yet in the file.
	pending map[string]string
	seq     int
	// unshown are the failed saves the viewer has not flashed, by seq: one that fails after the
	// viewer quit is reported on stderr instead (unreported).
	unshown map[int]string
	shown   map[string]int // the seq of the save each session shows (UI goroutine only)
	wg      sync.WaitGroup
}

// save asks for name and returns the command that writes it.
func (s *nicknameSaves) save(id, name string) tea.Cmd {
	s.mu.Lock()
	s.pending[id] = name
	s.mu.Unlock()
	s.wg.Add(1)
	return func() tea.Msg {
		defer s.wg.Done()
		s.saveMu.Lock()
		defer s.saveMu.Unlock()
		s.mu.Lock()
		name, ok := s.pending[id]
		s.mu.Unlock()
		if !ok {
			return nil // an earlier command already wrote this name
		}
		err := saveNickname(id, name)
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.pending[id] == name {
			delete(s.pending, id) // not when a newer name came while this one was written
		}
		s.seq++
		if err != nil {
			if s.unshown == nil {
				s.unshown = map[int]string{}
			}
			s.unshown[s.seq] = fmt.Sprintf("renaming session %s to %q failed: %v", id, name, err)
		}
		return nicknameSavedMsg{id: id, name: name, err: err, seq: s.seq}
	}
}

// shownFailure marks the failed save seq as flashed by the viewer.
func (s *nicknameSaves) shownFailure(seq int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.unshown, seq)
}

// unreported are the failed saves the viewer never flashed (it had quit), in the order they
// were written.
func (s *nicknameSaves) unreported() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	seqs := make([]int, 0, len(s.unshown))
	for q := range s.unshown {
		seqs = append(seqs, q)
	}
	sort.Ints(seqs)
	out := make([]string, len(seqs))
	for i, q := range seqs {
		out[i] = s.unshown[q]
	}
	return out
}

// pendingName is the name asked for id that is not in the file yet.
func (s *nicknameSaves) pendingName(id string) (string, bool) {
	if s == nil {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	name, ok := s.pending[id]
	return name, ok
}

// wait waits up to d for the saves in flight; false when one is still waiting (on the lock).
func (s *nicknameSaves) wait(d time.Duration) bool {
	if s == nil {
		return true
	}
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// nicknameSaved shows a saved nickname, or says the save failed. A successful save's message
// that arrives after a later successful save's is not shown: the file holds the later name. A
// failure changes nothing in the file, so it is flashed but does not hide an earlier success
// whose message comes after it, and one older than a success already shown is not flashed.
func (m *model) nicknameSaved(msg nicknameSavedMsg) {
	s := m.saves
	if msg.err != nil {
		if s != nil {
			s.shownFailure(msg.seq)
			if msg.seq < s.shown[msg.id] {
				return // a later save of this session succeeded: the file holds its name
			}
		}
		m.fail(fmt.Sprintf("rename to %q failed: %v", msg.name, msg.err))
		return
	}
	if s != nil {
		if s.shown == nil {
			s.shown = map[string]int{}
		}
		if msg.seq < s.shown[msg.id] {
			return
		}
		s.shown[msg.id] = msg.seq
	}
	if m.sessionsData == nil {
		m.sessionsData = map[string]SessionMetadata{}
	}
	meta := m.sessionsData[msg.id]
	meta.Nickname = msg.name
	m.sessionsData[msg.id] = meta
	m.rebuildSessionsTable()
	if msg.name == "" {
		m.setFlash("nickname cleared")
	} else {
		m.setFlash("renamed to " + msg.name)
	}
}
