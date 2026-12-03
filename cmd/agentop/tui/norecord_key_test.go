package tui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/cortex/cmd/agentop/apiclient"
	"github.com/rossoctl/cortex/core/pipeline"
)

// R asks before it stops a session's recording, saying what it does; y stops it and erases the
// session, so the session's next call is listed as not recorded, and the others are untouched.
func TestRKey_StopsTheHighlightedSessionsRecordingAndErasesIt(t *testing.T) {
	m, store := eraseStack(t, stackSession{"s1", claudeCode}, stackSession{"s2", claudeCode})
	cursorToSession(t, m, "s1")
	cmd := m.handleKey(keyRune('R'))
	if cmd == nil || m.clearConfirm == nil || !m.clearConfirm.noRecord {
		t.Fatal("R opened no stop-recording confirmation")
	}
	m.Update(cmd())
	text, hint := confirmText(m.clearConfirm)
	if !strings.Contains(text, `Stop recording session "s1" (claude-code, 1 event), and erase it`) ||
		!strings.Contains(text, "not recorded") || hint != "[y] stop and erase  [n] keep" {
		t.Fatalf("R says:\n%s\nhint %q", text, hint)
	}
	if cmd = m.handleKey(keyRune('y')); cmd == nil {
		t.Fatal("y sent nothing")
	}
	m.Update(cmd())
	if store.View("s1") != nil {
		t.Fatal("the server still holds s1")
	}
	if !strings.HasPrefix(m.flash, "stopped recording; erased session") || !strings.Contains(m.flash, "next calls are not recorded") {
		t.Fatalf("flash = %q", m.flash)
	}
	store.Append("s1", pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest, Host: "api.example.com"})
	store.Append("s2", pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest, Host: "api.example.com"})
	list, err := m.client.ListSessionsArchived(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range list.Sessions {
		if want := s.ID == "s1"; s.NoRecord != want {
			t.Errorf("%s: noRecord %v, want %v", s.ID, s.NoRecord, want)
		}
	}
}

// R works on the sessions pane only, and never on a shared bucket: Cortex never stops recording
// one, so R refuses rather than offering an erase that would not do what it says.
func TestRKey_OnlyOnOneConversationOnTheSessionsPane(t *testing.T) {
	m, _ := eraseStack(t, stackSession{"s1", nil}, stackSession{"default", nil})
	cursorToSession(t, m, "default")
	if m.handleKey(keyRune('R')); m.clearConfirm != nil {
		t.Fatal("R opened a confirmation on the default bucket")
	}
	if !strings.Contains(m.flash, "never stops recording") {
		t.Fatalf("flash = %q", m.flash)
	}
	cursorToSession(t, m, "s1")
	m.pane = paneAgents
	if m.handleKey(keyRune('R')); m.clearConfirm != nil {
		t.Fatal("R opened a confirmation on the agents pane")
	}
}

// A proxy that predates the route ignores ?norecord=1 and erases only. R says so as a failure,
// first, so nobody reads the session as stopped.
func TestStoppedFlash_AnOlderProxyIsNotStopped(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"sessions":1,"archivedSessions":1,"bytes":10}`))
	}))
	t.Cleanup(ts.Close)
	c := apiclient.New(ts.URL)
	msg := eraseSessions(context.Background(), func(ctx context.Context, id string) (apiclient.ClearResult, error) {
		return c.StopRecording(ctx, id, true)
	}, []string{"s1"})
	msg.name, msg.noRecord = `session "s1"`, true
	if got := erasedFlash(msg); !strings.HasPrefix(got, "NOT stopped: ") || !strings.Contains(got, "upgrade Cortex") ||
		!strings.Contains(got, `erased session "s1"`) {
		t.Fatalf("flash = %q", got)
	}
}
