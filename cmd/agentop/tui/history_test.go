package tui

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/rossoctl/cortex/cmd/agentop/apiclient"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
	"github.com/rossoctl/cortex/core/session/archive"
	"github.com/rossoctl/cortex/core/sessionapi"
)

// The refresh tick asks for the resident list only, and the archive's rows come from their own
// rare fetch: the archived response is the whole retained history, rebuilt by the server per
// request (#2469), so the tick must not carry it. A proxy without an archive never sees the
// archived fetch's parameter matter — it ignores it either way.
func TestLoadSessions_TheTickAsksOnlyTheResidentList(t *testing.T) {
	var path, query string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, query = r.URL.Path, r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"sessions":[{"id":"live","eventCount":3}]}`)
	}))
	defer ts.Close()
	m := &model{ctx: context.Background(), client: apiclient.New(ts.URL)}
	msg, ok := m.loadSessionsCmd()().(sessionsLoadedMsg)
	if !ok {
		t.Fatalf("loadSessionsCmd returned %T, want sessionsLoadedMsg", msg)
	}
	if path != "/v1/sessions" || query != "" {
		t.Fatalf("requested %s?%s, want /v1/sessions with no query", path, query)
	}
	if len(msg) != 1 || msg[0].ID != "live" {
		t.Fatalf("rows = %+v", msg)
	}
}

// loadArchivedCmd keeps only the rows the resident list does not hold, Resident false: the
// resident rows in that reply are the tick's business, and keeping them here would double them
// in the merge.
func TestLoadArchived_KeepsOnlyTheArchiveOnlyRows(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "archived=true" {
			t.Errorf("requested %s?%s, want ?archived=true", r.URL.Path, r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"sessions":[{"id":"live"},{"id":"old","resident":false}]}`)
	}))
	defer ts.Close()
	m := &model{ctx: context.Background(), client: apiclient.New(ts.URL)}
	msg, ok := m.loadArchivedCmd()().(archivedLoadedMsg)
	if !ok {
		t.Fatalf("loadArchivedCmd returned %T, want archivedLoadedMsg", msg)
	}
	if msg.err != nil {
		t.Fatalf("err = %v", msg.err)
	}
	if len(msg.rows) != 1 || msg.rows[0].ID != "old" || msg.rows[0].Resident == nil || *msg.rows[0].Resident {
		t.Fatalf("rows = %+v, want only the archive-only row", msg.rows)
	}
}

// An eviction takes a session off the resident list. The merge keeps it on screen only once an
// archived row holds it, so the list that loses it must fetch the archived rows at once: waiting
// for the slow timer would take the session off the screen for up to a minute — the disappearance
// d702bd6bd made the fetch unconditional to prevent.
func TestSessionsList_ALostResidentSessionFetchesTheArchivedRows(t *testing.T) {
	no := false
	fetches := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches++
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"sessions":[]}`)
	}))
	defer ts.Close()
	m := &model{ctx: context.Background(), client: apiclient.New(ts.URL), pane: paneSessions}
	m.Update(sessionsLoadedMsg{{ID: "gone", UpdatedAt: time.Now()}})
	if len(m.resident) != 1 || m.resident[0].ID != "gone" {
		t.Fatalf("resident = %+v", m.resident)
	}
	next, cmd := m.Update(sessionsLoadedMsg{{ID: "other", UpdatedAt: time.Now()}})
	m = next.(*model)
	if cmd == nil {
		t.Fatal("a session left the resident list and no archived fetch was asked for")
	}
	if _, ok := cmd().(archivedLoadedMsg); !ok {
		t.Fatalf("the fetch returned %T, want archivedLoadedMsg", cmd())
	}
	if fetches != 1 {
		t.Fatalf("archived fetches = %d, want 1", fetches)
	}
	// A session the archived rows already holds is moving lists, not disappearing: no fetch.
	m.Update(archivedLoadedMsg{rows: []session.SessionSummary{{ID: "gone", UpdatedAt: time.Now().Add(-time.Hour), Resident: &no}}})
	if _, cmd := m.Update(sessionsLoadedMsg{{ID: "other"}}); cmd != nil {
		t.Fatal("a session the archived rows holds triggered another archived fetch")
	}
	if !slices.ContainsFunc(m.sessions, func(s session.SessionSummary) bool { return s.ID == "gone" }) {
		t.Fatalf("the evicted session left the screen: %v", m.sessionRowIDs)
	}
}

// A failed archived fetch must not hold archivedFetching on for the rest of the run — the slow
// timer and the disappearance trigger both check it — and must not fail the connection: the
// resident list and the stream can be healthy. archivedAt not advancing is what makes the next
// tick retry.
func TestArchived_AFailedFetchDoesNotStickOrFailTheConnection(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer ts.Close()
	m := newTitleModel(t, nil)
	m.ctx, m.client = context.Background(), apiclient.New(ts.URL)
	cmd := m.loadArchivedCmd()
	if !m.archivedFetching {
		t.Fatal("the fetch did not set archivedFetching")
	}
	m.Update(cmd().(archivedLoadedMsg))
	if m.archivedFetching {
		t.Fatal("a failed fetch left archivedFetching set: the timer is off for the rest of the run")
	}
	if m.connState.phase == connFailed {
		t.Fatal("a failed archived fetch failed the whole connection")
	}
}

// A reply the previous session view asked for describes another pod's archive. backToPodsPane
// cancels the fetch's ctx, but a reply already read can still land, so the generation the fetch
// ran under is what drops it.
func TestArchived_AReplyFromALeftSessionViewIsDropped(t *testing.T) {
	m := newTitleModel(t, nil)
	m.ctx, m.client = context.Background(), apiclient.New("http://unused")
	m.loadArchivedCmd() // the fetch the view that was left still has in flight
	m.archivedGen++     // the pod was left and another entered
	no := false
	m.Update(archivedLoadedMsg{rows: []session.SessionSummary{{ID: "other-pods", Resident: &no}}})
	if len(m.archived) != 0 {
		t.Fatalf("a stale reply set the archived rows: %+v", m.archived)
	}
	if !m.archivedFetching {
		t.Fatal("a stale reply cleared archivedFetching while the new view's fetch runs")
	}
	// The reply the new view's own fetch returns is not stale.
	m.Update(m.loadArchivedCmd()().(archivedLoadedMsg))
	if m.archivedFetching {
		t.Fatal("the current reply left archivedFetching set")
	}
}

// An erase removes its rows from both list halves, and a clear removes all of them: the resident
// reply the erase asks for can land before the archived reply, and the merge would otherwise put
// the erased rows back on screen until the slow fetch lands.
func TestForgetSessions_AnErasedRowDoesNotComeBackBeforeTheArchivedReply(t *testing.T) {
	no := false
	m := newTitleModel(t, nil)
	m.archived = []session.SessionSummary{{ID: "gone", Resident: &no}, {ID: "kept", Resident: &no}}
	m.forgetSessions([]string{"gone"})
	m.Update(sessionsLoadedMsg{{ID: "live", UpdatedAt: time.Now()}})
	if slices.ContainsFunc(m.sessions, func(s session.SessionSummary) bool { return s.ID == "gone" }) {
		t.Fatalf("the erased session came back from the stale archived rows: %v", m.sessionRowIDs)
	}
	if !slices.ContainsFunc(m.sessions, func(s session.SessionSummary) bool { return s.ID == "kept" }) {
		t.Fatalf("the merge lost an archived row no erase named: %v", m.sessionRowIDs)
	}
}

// A row only the archive holds is an ordinary row: UPDATED says when it was last active, as for any
// other, rather than a marker standing in for the time.
func TestSessionsPane_ADiskOnlyRowShowsWhenItWasUpdated(t *testing.T) {
	m := newTitleModel(t, nil)
	no := false
	now := time.Now()
	old := now.Add(-48 * time.Hour)
	m.Update(sessionsLoadedMsg{
		{ID: "live-1", UpdatedAt: now},
		{ID: "old-2", UpdatedAt: old, Resident: &no, EventCount: 7},
	})
	if got := strings.Join(m.sessionRowIDs, ","); got != "live-1,old-2" {
		t.Fatalf("rows %s, want live-1,old-2", got)
	}
	if want := relTime(m.clock(), old); !rowHas(m.sessionsTbl.Rows()[1], want) {
		t.Fatalf("disk-only row %v does not show %q", m.sessionsTbl.Rows()[1], want)
	}
}

func rowHas(row []string, cell string) bool {
	for _, c := range row {
		if strings.TrimSpace(c) == cell {
			return true
		}
	}
	return false
}

// The whole path against a real session API and archive: history from a previous process is
// listed on the first fetch, with no key pressed, and Enter on it opens its timeline through the
// same snapshot a live session uses, since the server pages into the archive for it.
func TestHistory_AnArchivedSessionIsListedAndOpens(t *testing.T) {
	resetSettingsForTest(t) // New seeds the filter from Settings; another test's must not hide the row
	root := t.TempDir()
	prev, err := archive.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	prevStore := session.New(0, 0, 0)
	prevStore.AddRecorder(prev)
	for range 4 {
		prevStore.Append("old", pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest, Host: "api.example.com"})
	}
	prevStore.Close()
	prev.Close()

	a, err := archive.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	store := session.New(5*time.Minute, 100, 0)
	defer store.Close()
	store.AddRecorder(a)
	ts := httptest.NewServer(sessionapi.New(":0", store, sessionapi.WithArchive(a)).Server().Handler)
	defer ts.Close()

	m := New(context.Background(), apiclient.New(ts.URL)).(*model)
	m.width, m.height = 120, 40
	m.pane = paneSessions
	m.Update(m.loadSessionsCmd()())
	m.Update(m.loadArchivedCmd()())
	idx := slices.Index(m.sessionRowIDs, "old")
	if idx < 0 {
		t.Fatalf("the archived session is not listed: %v", m.sessionRowIDs)
	}
	m.sessionsTbl.SetCursor(idx)
	cmd := m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("Enter on an archived row fetched nothing")
	}
	msg := cmd()
	if b, ok := msg.(tea.BatchMsg); ok {
		msg = b[0]() // the snapshot; the timeline fetch for the tool rows comes after it
	}
	m.Update(msg)
	if n := len(m.events["old"]); n != 4 {
		t.Fatalf("the archived timeline holds %d events, want 4", n)
	}
}

// A proxy without an archive — any cluster sidecar — gets the same request, ignores the parameter
// and lists what it holds, and agentop says nothing about history it was never offered.
func TestHistory_AProxyWithoutAnArchiveListsItsSessionsQuietly(t *testing.T) {
	resetSettingsForTest(t)
	store := session.New(0, 0, 0)
	defer store.Close()
	store.Append("live", pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest})
	ts := httptest.NewServer(sessionapi.New(":0", store).Server().Handler)
	defer ts.Close()

	m := New(context.Background(), apiclient.New(ts.URL)).(*model)
	m.width, m.height = 120, 40
	m.pane = paneSessions
	m.Update(m.loadSessionsCmd()())
	if !slices.Contains(m.sessionRowIDs, "live") || m.flash != "" {
		t.Fatalf("rows %v flash %q, want live listed and no flash", m.sessionRowIDs, m.flash)
	}
}

// The sessions footer keeps its cost keys at 80 columns and offers no history key: history is
// always on.
func TestSessionsFooter_KeepsTheCostKeysAndHasNoHistoryKey(t *testing.T) {
	m := &model{pane: paneSessions}
	line := fitHintLine(m.helpView(), 80)
	for _, want := range []string{"[u] usage", "[$] spend", "[?] keys", "[q] quit"} {
		if !strings.Contains(line, want) {
			t.Errorf("at 80 columns the sessions footer lost %q: %q", want, line)
		}
	}
	for _, viaAgents := range []bool{false, true} {
		m.sessionsViaAgents = viaAgents
		if wide := fitHintLine(m.helpView(), 140); strings.Contains(wide, "[H]") {
			t.Errorf("viaAgents=%v: the footer still offers [H]: %q", viaAgents, wide)
		}
	}
}

// A row only the archive holds is never what the harvest is waiting on. Thirty days of history
// carry rows nothing can name — default, pending:*, agents with no transcripts on this machine —
// and counting them held the gate open, so the transcript tree was re-walked at the backoff cap
// forever. The same row, once its session resumes, is resident and counts again.
func TestHarvestGate_IgnoresRowsOnlyTheArchiveHolds(t *testing.T) {
	no := false
	m := newTitleModel(t, nil)
	m.sessions = []session.SessionSummary{{ID: "default", UpdatedAt: time.Now().Add(-time.Hour), Resident: &no}}
	if m.untitledSettled(time.Now()) || m.untitledFresh() {
		t.Fatal("an archive-only row opened the harvest gate")
	}
	if counted, fresh := m.countUntitled(); len(counted) != 0 || fresh {
		t.Fatalf("countUntitled counted an archive-only row: %v %v", counted, fresh)
	}
	if m.harvestNamedSomething(map[string]SessionMetadata{"default": {Title: "named"}}) {
		t.Fatal("a harvest naming an archive-only row counted as progress")
	}
	m.sessions[0].Resident = nil
	if !m.untitledSettled(time.Now()) || !m.untitledFresh() {
		t.Fatal("the same row, resident, did not open the gate")
	}
}
