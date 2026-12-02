package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
	"github.com/rossoctl/cortex/core/sessionapi"
)

func archiveConfig(dir string, enabled *bool) *config.Config {
	return &config.Config{Session: config.SessionConfig{Archive: &config.SessionArchiveConfig{Dir: dir, Enabled: enabled}}}
}

func getJSON(t *testing.T, url string, v any) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %s", url, resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		t.Fatal(err)
	}
}

// A gateway pod restart keeps its sessions: the second process lists s1 from disk alone.
func TestEnvoyArchive_SurvivesRestart(t *testing.T) {
	cfg := archiveConfig(t.TempDir(), nil)

	store1 := session.New(0, 0, 0)
	arch1 := openEnvoyArchive(cfg, store1)
	if arch1 == nil {
		t.Fatal("archive did not open")
	}
	for range 2 {
		store1.Append("s1", pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest})
	}
	store1.Close()
	if err := arch1.Close(); err != nil {
		t.Fatal(err)
	}

	store2 := session.New(0, 0, 0)
	arch2 := openEnvoyArchive(cfg, store2)
	if arch2 == nil {
		t.Fatal("archive did not reopen")
	}
	ts := httptest.NewServer(sessionapi.New(":0", store2, sessionapi.WithArchive(arch2)).Server().Handler)
	t.Cleanup(func() {
		ts.Close()
		store2.Close()
		_ = arch2.Close()
	})

	var list struct {
		Sessions []session.SessionSummary `json:"sessions"`
	}
	getJSON(t, ts.URL+"/v1/sessions?archived=true", &list)
	if len(list.Sessions) != 1 || list.Sessions[0].ID != "s1" {
		t.Fatalf("archived list = %+v, want s1 only", list.Sessions)
	}
	var view pipeline.SessionView
	getJSON(t, ts.URL+"/v1/sessions/s1", &view)
	if len(view.Events) != 2 {
		t.Fatalf("s1 has %d events, want 2", len(view.Events))
	}
}

func TestEnvoyArchive_OffWithoutDir(t *testing.T) {
	store := session.New(0, 0, 0)
	t.Cleanup(store.Close)
	if a := openEnvoyArchive(archiveConfig("", nil), store); a != nil {
		_ = a.Close()
		t.Fatal("archive opened without session.archive.dir")
	}
	if a := openEnvoyArchive(&config.Config{}, store); a != nil {
		_ = a.Close()
		t.Fatal("archive opened with no session.archive block")
	}
}

func TestEnvoyArchive_OffWhenDisabled(t *testing.T) {
	store := session.New(0, 0, 0)
	t.Cleanup(store.Close)
	off := false
	if a := openEnvoyArchive(archiveConfig(t.TempDir(), &off), store); a != nil {
		_ = a.Close()
		t.Fatal("archive opened with session.archive.enabled: false")
	}
}

// No session store (session tracking off) means nothing to archive.
func TestEnvoyArchive_OffWithoutStore(t *testing.T) {
	if a := openEnvoyArchive(archiveConfig(t.TempDir(), nil), nil); a != nil {
		_ = a.Close()
		t.Fatal("archive opened without a session store")
	}
}
