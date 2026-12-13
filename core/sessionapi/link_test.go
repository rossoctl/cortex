package sessionapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
	"github.com/rossoctl/cortex/core/session/archive"
)

// GET /v1/sessions links a process's pending bucket to the session it named, on the wire.
func TestHandleList_LinksAPendingBucketToItsSession(t *testing.T) {
	ts, store := newTestServer(t)
	bucket := session.PendingID("claude-code", "100.5")
	t0 := time.Now()
	store.Append(bucket, pipeline.SessionEvent{At: t0, Phase: pipeline.SessionRequest, Proc: "100.5"})
	store.Append("s1", pipeline.SessionEvent{At: t0.Add(time.Second), Phase: pipeline.SessionRequest,
		Proc: "100.5", SessionHeader: session.ClaudeCodeSessionHeader})

	resp, err := http.Get(ts.URL + "/v1/sessions")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		Sessions []struct {
			ID        string                `json:"id"`
			Procs     []string              `json:"procs"`
			LinkedTo  []session.PendingLink `json:"linkedTo"`
			LinkedAll bool                  `json:"linkedAll"`
		} `json:"sessions"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	var sawBucket, sawSession bool
	for _, s := range body.Sessions {
		switch s.ID {
		case bucket:
			sawBucket = true
			if len(s.LinkedTo) != 1 || s.LinkedTo[0].Session != "s1" || !s.LinkedAll {
				t.Errorf("bucket linkedTo %+v linkedAll %v, want s1, all", s.LinkedTo, s.LinkedAll)
			}
		case "s1":
			sawSession = true
			if len(s.Procs) != 1 || s.Procs[0] != "100.5" {
				t.Errorf("s1 procs = %v, want [100.5]", s.Procs)
			}
		}
	}
	if !sawBucket || !sawSession {
		t.Fatalf("list = %+v", body.Sessions)
	}
}

// The plain list keeps a resident pending bucket's link to a session only the archive holds
// — eviction is least-recently-updated, so the session a bucket's calls belong to can leave
// the store before the bucket does. Link needs the evicted session's procSpans, which are not
// on the wire, so the server supplies them for the computation and returns only resident rows.
func TestHandleList_AResidentBucketKeepsItsLinkToAnArchivedSession(t *testing.T) {
	// A previous process recorded s1 naming the proc's session; the store of this process
	// holds only the bucket, whose calls continue inside s1's span.
	root := t.TempDir()
	prev, err := archive.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	prevStore := session.New(0, 0, 0)
	prevStore.AddRecorder(prev)
	t0 := time.Now()
	for _, at := range []time.Time{t0, t0.Add(5 * time.Second)} {
		prevStore.Append("s1", pipeline.SessionEvent{At: at, Phase: pipeline.SessionRequest,
			Proc: "100.5", SessionHeader: session.ClaudeCodeSessionHeader})
	}
	prevStore.Close()
	if err := prev.Close(); err != nil {
		t.Fatal(err)
	}

	a, err := archive.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	store := session.New(0, 0, 0)
	store.AddRecorder(a)
	srv := New(":0", store, WithArchive(a))
	ts := httptest.NewServer(srv.server.Handler)
	t.Cleanup(func() {
		ts.Close()
		store.Close()
		a.Close()
	})

	bucket := session.PendingID("claude-code", "100.5")
	store.Append(bucket, pipeline.SessionEvent{At: t0.Add(2 * time.Second), Phase: pipeline.SessionRequest, Proc: "100.5"})

	for _, url := range []string{ts.URL + "/v1/sessions", ts.URL + "/v1/sessions?archived=true"} {
		var body struct {
			Sessions []struct {
				ID       string                `json:"id"`
				LinkedTo []session.PendingLink `json:"linkedTo"`
			} `json:"sessions"`
		}
		resp, err := http.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		var linked []string
		var sawBucket bool
		for _, s := range body.Sessions {
			if s.ID != bucket {
				continue
			}
			sawBucket = true
			for _, l := range s.LinkedTo {
				linked = append(linked, l.Session)
			}
		}
		if !sawBucket {
			t.Fatalf("%s does not list the bucket: %+v", url, body.Sessions)
		}
		if !slices.Contains(linked, "s1") {
			t.Errorf("%s bucket linkedTo %v, want s1 among them", url, linked)
		}
	}
}
