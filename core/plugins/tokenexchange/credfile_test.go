package tokenexchange

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/pipeline"
)

// credServer is a token endpoint that records the client credentials
// of the last request.
type credServer struct {
	*httptest.Server
	mu                     sync.Mutex
	clientID, clientSecret string
}

func newCredServer(t *testing.T) *credServer {
	t.Helper()
	s := &credServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.clientID, s.clientSecret = r.FormValue("client_id"), r.FormValue("client_secret")
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "new-token", "token_type": "Bearer", "expires_in": 300,
		})
	}))
	t.Cleanup(s.Close)
	return s
}

// configureCreds configures p against srv. identity is the JSON body of
// the identity block without its type.
func configureCreds(t *testing.T, p *TokenExchange, srv *credServer, identity string) {
	t.Helper()
	raw := []byte(`{
	  "token_url":"` + srv.URL + `",
	  "default_policy":"exchange",
	  "routes":{"rules":[{"host":"target-svc","target_audience":"target-aud"}]},
	  "identity":{"type":"client-secret",` + identity + `}
	}`)
	if err := p.Configure(raw); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
}

// exchangeSends runs one routed exchange and checks the credentials that
// the token endpoint got.
func exchangeSends(t *testing.T, p *TokenExchange, srv *credServer, wantID, wantSecret string) {
	t.Helper()
	pctx := &pipeline.Context{
		Direction: pipeline.Outbound,
		Host:      "target-svc",
		Headers:   http.Header{"Authorization": []string{"Bearer user-token"}},
	}
	if action := invokeOnRequest(p, pctx); action.Type != pipeline.Continue {
		t.Fatalf("got %v, want Continue", action.Type)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.clientID != wantID || srv.clientSecret != wantSecret {
		t.Fatalf("token endpoint got (%q, %q), want (%q, %q)", srv.clientID, srv.clientSecret, wantID, wantSecret)
	}
}

// pollAndWrite runs Init with the tick seam, writes files between two
// ticks, and waits until the poller has loaded them.
func pollAndWrite(t *testing.T, p *TokenExchange, files map[string]string) {
	t.Helper()
	ticks := make(chan time.Time)
	loaded := make(chan struct{})
	p.credTicks = ticks
	p.onCredLoaded = func() { close(loaded) }
	if err := p.Init(context.Background()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	// Unbuffered: the send returns only after the poller has read and missed.
	ticks <- time.Time{}
	for path, v := range files {
		if err := os.WriteFile(path, []byte(v+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// All files exist now, so at most one more tick is needed.
	select {
	case ticks <- time.Time{}:
		<-loaded
	case <-loaded:
	}
	if !p.Ready() {
		t.Fatal("Ready() = false after the credential files loaded")
	}
}

func writeFile(t *testing.T, path, v string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(v), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestConfigure_ReadsCredentialFilesPresentAtStart(t *testing.T) {
	dir := t.TempDir()
	idPath, secretPath := filepath.Join(dir, "client-id.txt"), filepath.Join(dir, "client-secret.txt")
	writeFile(t, idPath, "file-id\n")
	writeFile(t, secretPath, "file-secret\n")
	srv := newCredServer(t)
	p := NewTokenExchange()
	configureCreds(t, p, srv, `"client_id_file":"`+idPath+`","client_secret_file":"`+secretPath+`"`)
	if !p.Ready() {
		t.Fatal("Ready() = false with both credential files present")
	}
	exchangeSends(t, p, srv, "file-id", "file-secret")
}

func TestInit_LoadsCredentialFilesThatAppearLater(t *testing.T) {
	dir := t.TempDir()
	idPath, secretPath := filepath.Join(dir, "client-id.txt"), filepath.Join(dir, "client-secret.txt")
	srv := newCredServer(t)
	p := NewTokenExchange()
	configureCreds(t, p, srv, `"client_id_file":"`+idPath+`","client_secret_file":"`+secretPath+`"`)
	if p.Ready() {
		t.Fatal("Ready() = true before the credential files exist")
	}
	pollAndWrite(t, p, map[string]string{idPath: "late-id", secretPath: "late-secret"})
	exchangeSends(t, p, srv, "late-id", "late-secret")
}

func TestInit_LoadsAClientSecretFileThatWasEmpty(t *testing.T) {
	secretPath := filepath.Join(t.TempDir(), "client-secret.txt")
	writeFile(t, secretPath, "")
	srv := newCredServer(t)
	p := NewTokenExchange()
	configureCreds(t, p, srv, `"client_id":"agent","client_secret_file":"`+secretPath+`"`)
	if p.Ready() {
		t.Fatal("Ready() = true with an empty client secret file")
	}
	pollAndWrite(t, p, map[string]string{secretPath: "late-secret"})
	exchangeSends(t, p, srv, "agent", "late-secret")
}
