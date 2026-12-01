package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"

	"github.com/rossoctl/cortex/cmd/agentop/apiclient"
	"github.com/rossoctl/cortex/cmd/agentop/edit"
)

// A refusal on a standard 80x24 terminal: `$` names the rows it needs, in amber. Beside the
// connection state the reason ran off the bar, so the reason shows alone. A key pressed at once
// leaves it up; once flashDuration has passed too, it is gone.
func TestRefusal_ShowsWholeUntilAKeyAndFlashDuration(t *testing.T) {
	m := fitModel(t, paneEvents, 80, 24, cursorRowsFixture(60))
	m.connState = connStateInfo{phase: connOpen}
	m.handleKey(keyRune('$'))

	const want = "spend: the breakdown needs 29 rows, this terminal has 24"
	if m.flash != want || !m.flashSticky {
		t.Fatalf("flash %q sticky=%v, want %q sticky", m.flash, m.flashSticky, want)
	}
	if line := barLine(t, m, "refusal 80"); !strings.Contains(line, want) {
		t.Errorf("the refusal is cut: %q", line)
	}
	withProfile(t, termenv.TrueColor)
	if !strings.Contains(m.footerView(), barInk(styleWarn).Render(want)) {
		t.Error("the refusal is not in amber")
	}

	m.handleKey(keyRune('j'))
	if !strings.Contains(m.footerView(), barInk(styleWarn).Render(want)) {
		t.Error("a key pressed at once dismissed the refusal before it could be read")
	}
	m.flashUntil = time.Now().Add(-time.Second)
	if strings.Contains(m.footerView(), want) {
		t.Error("the refusal outlived both a key and flashDuration")
	}
}

// catalogErr is what P shows when the proxy is down.
const catalogErr = `catalog fetch failed: Get "http://127.0.0.1:47601/v1/plugins": dial tcp 127.0.0.1:47601: connect: connection refused`

// An error too long for the bar stands alone and keeps what failed and why: its start and its
// end.
func TestLongError_KeepsItsStartAndEnd(t *testing.T) {
	m := newTestDetailModel(t)
	m.width = 80
	m.connState = connStateInfo{phase: connOpen}
	m.fail(catalogErr)

	line := barLine(t, m, "long error 80")
	for _, want := range []string{"catalog fetch failed: Get", "connect: connection refused"} {
		if !strings.Contains(line, want) {
			t.Errorf("the error lost %q: %q", want, line)
		}
	}
	if strings.Contains(line, "● connected") {
		t.Errorf("the connection state takes room the error needs: %q", line)
	}
}

// On a picker an error too long for the bar keeps its start and its end too.
func TestPickerError_KeepsItsStartAndEnd(t *testing.T) {
	pm := newPickerModel(context.Background(), &fakeLister{namespaces: fixtureNamespaces}, nil)
	updated, _ := pm.Update(pm.Init()())
	m := updated.(*model)
	m.width, m.height = 80, 24
	m.fail(catalogErr)

	view := strings.Split(m.View(), "\n")
	line := ansi.Strip(view[len(view)-1])
	for _, want := range []string{"catalog fetch failed: Get", "connect: connection refused"} {
		if !strings.Contains(line, want) {
			t.Errorf("the error lost %q: %q", want, line)
		}
	}
}

// A sticky note keeps the connection state: at 100 columns a yank's path fits alone but not
// beside it, and is cut from the left.
func TestStickyNote_KeepsTheConnectionState(t *testing.T) {
	const path = "/Users/you/.cortex/agentop-events/20260910-223650-80907711.json"
	m := newTestDetailModel(t)
	m.width = 100
	m.connState = connStateInfo{phase: connOpen}
	m.setStickyFlash("yanked → " + path)

	if line := barLine(t, m, "note 100"); !strings.Contains(line, "● connected") || !strings.Contains(line, "80907711.json") {
		t.Errorf("the note dropped the connection state or its filename: %q", line)
	}
}

// An error that lands while the search prompt is open keeps the prompt's hints: there `?` and
// `q` are typed, not keys.
func TestError_KeepsTheSearchPromptsHints(t *testing.T) {
	m := fitModel(t, paneEvents, 120, 24, cursorRowsFixture(5))
	m.openSearch(paneEvents)
	m.fail("details search failed: context deadline exceeded")

	line := barLine(t, m, "search 120")
	if !strings.Contains(line, "type to search") || strings.Contains(line, "[q] quit") {
		t.Errorf("the bar does not keep the search prompt's hints: %q", line)
	}
}

// An older page that arrives after an error leaves the error up: it clears only its own note.
func TestOlderPage_LeavesAnErrorUp(t *testing.T) {
	m := pagedModel(t, pagedEvents(511, 10))
	m.fail(catalogErr)
	m.applyOlderPage(olderPageLoadedMsg{id: "sess-1", events: pagedEvents(501, 10), serverOldest: 1})

	if m.flash != catalogErr {
		t.Errorf("the page replaced the error with %q", m.flash)
	}
}

// A reload the proxy rejects after the edit overlay was dismissed is reported in red.
func TestBackgroundReloadFailure_IsStickyAndRed(t *testing.T) {
	const reloadErr = "unreloadable field changed, pod restart required: [listener.*]"
	m := newTestDetailModel(t)
	m.editState = editState{phase: editPhaseBackground, generation: 3}
	m.Update(genRolledBackMsg{gen: 3, RolledBackMsg: edit.RolledBackMsg{ReloadErr: reloadErr}})

	if !strings.Contains(m.flash, "hot-reload failed: "+reloadErr) || !m.flashSticky {
		t.Fatalf("flash %q sticky=%v, want a sticky hot-reload failure", m.flash, m.flashSticky)
	}
	withProfile(t, termenv.TrueColor)
	if !strings.Contains(m.footerView(), barInk(styleError).Render(m.flash)) {
		t.Error("the reload failure is not in red")
	}
}

// Most view changes save the settings, so a save that fails is red but timed.
func TestSettingsSaveFailure_IsTimedAndRed(t *testing.T) {
	m := newTestDetailModel(t)
	m.save = func(UserSettings) error {
		return errors.New("createtemp /Users/you/.cortex/.agentop-config.yaml.*.tmp: read-only file system")
	}
	m.persistSettings()

	if m.flashSticky || m.flashTone != toneError {
		t.Fatalf("sticky=%v tone=%v, want a timed error", m.flashSticky, m.flashTone)
	}
	withProfile(t, termenv.TrueColor)
	if !strings.Contains(m.footerView(), barInk(styleError).Render(m.flash)) {
		t.Error("the save failure is not in red")
	}
}

// A clear or an erase the proxy declines is a refusal, one that went wrong an error, and one that
// went through a timed note.
func TestClearAndErase_Tones(t *testing.T) {
	refused := fmt.Errorf("%w: %s", apiclient.ErrClearRefused,
		"this Cortex does not accept an erase: it is not bound to loopback only (listener.bind_loopback_only)")
	for _, tc := range []struct {
		name   string
		apply  func(m *model)
		tone   flashTone
		sticky bool
	}{
		{"clear unsupported", func(m *model) { m.applyClearDone(clearDoneMsg{err: apiclient.ErrClearUnsupported}) }, toneRefusal, true},
		{"clear refused", func(m *model) {
			m.applyClearDone(clearDoneMsg{err: refused})
		}, toneRefusal, true},
		{"clear failed", func(m *model) {
			m.applyClearDone(clearDoneMsg{err: errors.New(`Delete "http://127.0.0.1:47601/v1/sessions": dial tcp 127.0.0.1:47601: connect: connection refused`)})
		}, toneError, true},
		{"clear kept on disk", func(m *model) {
			m.applyClearDone(clearDoneMsg{res: apiclient.ClearResult{Sessions: 3, ArchiveError: "unlinkat /Users/you/.cortex/sessions/data/010e2a51bb7a357dae6aeb0b10de3c59: permission denied"}})
		}, toneError, true},
		{"cleared", func(m *model) { m.applyClearDone(clearDoneMsg{res: apiclient.ClearResult{Sessions: 3}}) }, toneNote, false},
		{"erase unsupported", func(m *model) {
			m.notifyErased(erasedMsg{name: `session "a"`, asked: 1, err: apiclient.ErrDeleteUnsupported})
		}, toneRefusal, true},
		{"erase refused", func(m *model) {
			m.notifyErased(erasedMsg{name: `session "a"`, asked: 1, err: refused})
		}, toneRefusal, true},
		{"erase partly failed", func(m *model) {
			m.notifyErased(erasedMsg{name: "of claude-code's sessions", agent: true, asked: 2, gone: []string{"a"}, err: errors.New("context deadline exceeded")})
		}, toneError, true},
		{"erased from memory only", func(m *model) {
			m.notifyErased(erasedMsg{name: `session "a"`, asked: 1, memOnly: []string{"a"}, diskErr: "unlinkat /Users/you/.cortex/sessions/data/010e2a51bb7a357dae6aeb0b10de3c59: permission denied"})
		}, toneError, true},
		{"erased", func(m *model) { m.notifyErased(erasedMsg{name: `session "a"`, asked: 1, gone: []string{"a"}}) }, toneNote, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := fitModel(t, paneSessions, 120, 24, nil)
			tc.apply(m)
			if m.flashTone != tc.tone || m.flashSticky != tc.sticky {
				t.Errorf("%q: tone %v sticky %v, want tone %v sticky %v",
					m.flash, m.flashTone, m.flashSticky, tc.tone, tc.sticky)
			}
		})
	}
}
