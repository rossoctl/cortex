package tui

import (
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/rossoctl/cortex/core/observe/claude"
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
	return claude.SetNickname(path, id, name)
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
		return nicknameSavedMsg{id: id, name: name, err: err, seq: s.seq}
	}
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

// nicknameSaved shows a saved nickname, or says the save failed. A save's message that arrives
// after a later save's is not shown: the file holds the later name.
func (m *model) nicknameSaved(msg nicknameSavedMsg) {
	if s := m.saves; s != nil {
		if s.shown == nil {
			s.shown = map[string]int{}
		}
		if msg.seq < s.shown[msg.id] {
			return
		}
		s.shown[msg.id] = msg.seq
	}
	if msg.err != nil {
		m.setFlash("rename failed: " + msg.err.Error())
		return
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
