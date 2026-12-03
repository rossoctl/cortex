package forwardproxy

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
	"github.com/rossoctl/cortex/core/session/archive"
)

// archivedProxy is one run of the proxy: a session store that records into the archive at root,
// as a laptop install does. stop closes it all, as a proxy restart does.
type archivedProxy struct {
	proxy *httptest.Server
	store *session.Store
	arch  *archive.Archive
}

func startArchivedProxy(t *testing.T, root string) *archivedProxy {
	t.Helper()
	arch, err := archive.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	p, err := pipeline.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	store := session.New(5*time.Minute, 100, 0)
	store.AddRecorder(arch)
	srv := &Server{OutboundPipeline: pipeline.NewHolder(p), Sessions: store, Client: http.DefaultClient,
		SessionIDHeaders: []string{session.ClaudeCodeSessionHeader}}
	ap := &archivedProxy{proxy: httptest.NewServer(srv.Handler()), store: store, arch: arch}
	t.Cleanup(func() { ap.stop(t) })
	return ap
}

// stop closes the proxy, the archive and the store. A second call is a no-op.
func (ap *archivedProxy) stop(t *testing.T) {
	t.Helper()
	if ap.proxy == nil {
		return
	}
	ap.proxy.Close()
	ap.proxy = nil
	if err := ap.arch.Close(); err != nil {
		t.Errorf("archive close: %v", err)
	}
	ap.store.Close()
}

func listedNoRecord(st *session.Store, id string) (noRecord, found bool) {
	for _, sum := range st.ListSessions() {
		if sum.ID == id {
			return sum.NoRecord, true
		}
	}
	return false, false
}

// segmentFiles lists every segment under root.
func segmentFiles(t *testing.T, root string) []string {
	t.Helper()
	var segs []string
	if err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasSuffix(p, ".jsonl.zst") {
			segs = append(segs, p)
		}
		return nil
	}); err != nil {
		t.Fatalf("scan %s: %v", root, err)
	}
	return segs
}

// The --continue path, end to end (#1923): agentop exec --no-record sends X-Cortex-Record: off
// on every request; the proxy restarts; claude --continue sends the same session id with no
// header. The continued requests are withheld, nothing of the session reaches the disk, and the
// session is still listed as not recorded.
func TestNoRecord_ContinueAfterAProxyRestart(t *testing.T) {
	const id = "11111111-2222-3333-4444-555555555555"
	backend := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer backend.Close()
	root := t.TempDir()

	first := startArchivedProxy(t, root)
	for range 2 {
		postThrough(t, first.proxy, backend.URL+"/v1/messages", `{}`, http.Header{
			model.RecordHeader:              {"off"},
			session.ClaudeCodeSessionHeader: {id},
		})
	}
	first.stop(t)

	second := startArchivedProxy(t, root)
	for range 2 {
		postThrough(t, second.proxy, backend.URL+"/v1/messages", `{}`, http.Header{
			session.ClaudeCodeSessionHeader: {id},
		})
	}
	if noRec, found := listedNoRecord(second.store, id); !found || !noRec {
		t.Fatalf("the continued session: listed %v, NoRecord %v; want it listed as not recorded", found, noRec)
	}
	second.stop(t)
	if segs := segmentFiles(t, root); len(segs) != 0 {
		t.Fatalf("segments on disk %v after --continue, want none", segs)
	}
}

// The own-session rule holds for the sticky mark: a flagged request that names no session is
// filed by fallback to the active session, and must not make that session's mark sticky. After a
// restart the session is recorded and listed as usual.
func TestNoRecord_AFallbackFiledFlagMakesNothingSticky(t *testing.T) {
	const id = "11111111-2222-3333-4444-555555555555"
	backend := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer backend.Close()
	root := t.TempDir()

	first := startArchivedProxy(t, root)
	postThrough(t, first.proxy, backend.URL+"/v1/messages", `{}`, http.Header{session.ClaudeCodeSessionHeader: {id}})
	postThrough(t, first.proxy, backend.URL+"/v1/messages", `{}`, http.Header{model.RecordHeader: {"off"}})
	if v := first.store.View(id); v == nil || len(v.Events) != 4 {
		t.Fatalf("the header-less request was not filed to the active session: %+v", v)
	}
	if noRec, _ := listedNoRecord(first.store, id); noRec {
		t.Fatal("a fallback-filed flag marked the active session")
	}
	first.stop(t)

	second := startArchivedProxy(t, root)
	postThrough(t, second.proxy, backend.URL+"/v1/messages", `{}`, http.Header{session.ClaudeCodeSessionHeader: {id}})
	if noRec, _ := listedNoRecord(second.store, id); noRec {
		t.Fatal("after a restart the session is listed as not recorded")
	}
	if second.arch.Withheld(id) {
		t.Fatal("the archive marks the session")
	}
	second.stop(t)

	third, err := archive.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer third.Close()
	if got := third.LastSeq(id); got != 6 {
		t.Fatalf("the archive holds the session up to seq %d, want all 6 rows recorded", got)
	}
}
