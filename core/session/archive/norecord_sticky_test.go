package archive

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/session"
)

// listedAs reports whether st lists id, and with NoRecord.
func listedAs(st *session.Store, id string) (found, noRecord bool) {
	for _, sum := range st.ListSessions() {
		if sum.ID == id {
			return true, sum.NoRecord
		}
	}
	return false, false
}

// The --continue path (#1923): a session launched with X-Cortex-Record: off, then continued
// without the header, under the same session id, after the proxy restarted and long after
// retention_days. Its opt-out is sticky per session id: the later unflagged rows are withheld, and
// the list still shows the session as not recorded. A DELETE turns recording back on.
func TestNoRecord_ContinueAfterARestartStaysWithheld(t *testing.T) {
	const id = "11111111-2222-3333-4444-555555555555"
	root, clk := t.TempDir(), newClock()
	a := openTest(t, root, clk, WithRetentionDays(1))
	st := session.New(0, 0, 0)
	st.AddRecorder(a)
	for _, e := range flagged(synthSession(360, 1, 512)) {
		st.Append(id, e) // agentop exec --no-record: every request carries the header
	}
	settle(a)
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	st.Close()

	clk.advance(10 * 24 * time.Hour) // the person continues the session days later
	b := openTest(t, root, clk, WithRetentionDays(1))
	defer b.Close()
	st = session.New(0, 0, 0)
	defer st.Close()
	st.AddRecorder(b)
	tick(b) // retention runs before the continued session's first request
	for _, e := range synthSession(361, 1, 512) {
		st.Append(id, e) // claude --continue: the same id, no header
	}
	settle(b)
	if found, noRec := listedAs(st, id); !found || !noRec {
		t.Fatalf("after the restart: listed %v, NoRecord %v; want the session listed as not recorded", found, noRec)
	}
	tick(b)
	if segs := segmentsIn(t, root, id); len(segs) != 0 {
		t.Fatalf("segments %v after --continue, want none", segs)
	}
	m, err := readMeta(filepath.Join(root, dataDirName, dirName(id)))
	if err != nil || !m.Summary.NoRecord() {
		t.Fatalf("the marker after retention: %v, marked %v", err, err == nil && m.Summary.NoRecord())
	}

	// Turned back on explicitly: a DELETE (agentop x) removes the mark, in the store and on disk.
	st.Delete(id)
	if _, err := b.AwaitDelete(id, 5*time.Second); err != nil {
		t.Fatalf("delete: %v", err)
	}
	for _, e := range synthSession(362, 1, 512) {
		st.Append(id, e)
	}
	settle(b)
	if _, noRec := listedAs(st, id); noRec {
		t.Fatal("after a DELETE the session is still listed as not recorded")
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if got := onDisk(t, root, id); len(got) != 3 {
		t.Fatalf("after a DELETE %s holds %d events, want the 3 recorded since", id, len(got))
	}
}

// From the hostile review: after a DELETE, which turns recording back on, the session is not
// listed as not recorded while the delete still waits for the writer (a slow disk): its rows are
// recorded once the delete applies, so the list must not call it private in between.
func TestNoRecord_AQueuedDeleteIsNotListedAsWithheld(t *testing.T) {
	const id = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	root := t.TempDir()
	a := openTest(t, root, newClock())
	st := session.New(0, 0, 0)
	defer st.Close()
	st.AddRecorder(a)
	for _, e := range flagged(synthSession(365, 1, 256)) {
		st.Append(id, e)
	}
	settle(a)

	release, entered := make(chan struct{}), make(chan struct{})
	go a.inWriter(func() { close(entered); <-release }) // the writer stalls
	<-entered
	st.Delete(id) // queued behind the stall
	for _, e := range synthSession(366, 1, 256) {
		st.Append(id, e)
	}
	_, noRec := listedAs(st, id)
	close(release)
	settle(a)
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if recorded := len(onDisk(t, root, id)); noRec || recorded != 3 {
		t.Fatalf("with the delete queued: listed NoRecord %v; %d rows recorded after it, want false and 3", noRec, recorded)
	}
}

// The same for a CLEAR (agentop X) still waiting for the writer.
func TestNoRecord_AQueuedClearIsNotListedAsWithheld(t *testing.T) {
	const id = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	a := openTest(t, t.TempDir(), newClock())
	defer a.Close()
	st := session.New(0, 0, 0)
	defer st.Close()
	st.AddRecorder(a)
	for _, e := range flagged(synthSession(367, 1, 256)) {
		st.Append(id, e)
	}
	settle(a)

	release, entered := make(chan struct{}), make(chan struct{})
	go a.inWriter(func() { close(entered); <-release })
	<-entered
	st.Clear()
	for _, e := range synthSession(368, 1, 256) {
		st.Append(id, e)
	}
	_, noRec := listedAs(st, id)
	close(release)
	settle(a)
	if noRec {
		t.Fatal("with the clear queued, the session is listed as not recorded")
	}
}

// A marker never expires: prune keeps it however long the session has been quiet, so a session
// that opted out stays withheld until a DELETE or CLEAR. Only a session that holds no mark goes.
func TestNoRecord_PruneNeverExpiresAMarker(t *testing.T) {
	root, clk := t.TempDir(), newClock()
	a := openTest(t, root, clk, WithRetentionDays(1))
	defer a.Close()
	r := newRecorder(a)
	r.record("marked", flagged(synthSession(363, 1, 512))...)
	r.record("plain", synthSession(364, 1, 512)...)
	settle(a)
	clk.advance(400 * 24 * time.Hour)
	tick(a)
	var marked, plain bool
	a.inWriter(func() {
		s := a.sessions["marked"]
		marked = s != nil && s.meta.Summary.NoRecord()
		plain = a.sessions["plain"] != nil
	})
	if !marked {
		t.Fatal("prune expired a withheld session's marker")
	}
	if plain {
		t.Fatal("prune kept a recorded session past retention")
	}
	if !a.Withheld("marked") || a.Withheld("plain") {
		t.Fatalf("Withheld: marked %v, plain %v; want true, false", a.Withheld("marked"), a.Withheld("plain"))
	}
}
