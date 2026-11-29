package jwtvalidation

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// configureWithAudienceFile configures p with an audience_file at path.
// The JWKS URL is never fetched: these tests do not verify tokens.
func configureWithAudienceFile(t *testing.T, p *JWTValidation, path string) {
	t.Helper()
	raw := []byte(`{"issuer":"http://ex","jwks_url":"http://127.0.0.1:1/certs","audience_file":"` + path + `"}`)
	if err := p.Configure(raw); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
}

// waitForAudience runs Init with the tick seam, writes the file between
// two ticks, and waits until the poller has loaded it.
func waitForAudience(t *testing.T, p *JWTValidation, path, value string) {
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
	if err := os.WriteFile(path, []byte(value+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The read after the first tick can already see the file.
	select {
	case ticks <- time.Time{}:
		<-loaded
	case <-loaded:
	}
	if !p.Ready() {
		t.Fatal("Ready() = false after the audience file loaded")
	}
	if got := p.inner.InboundAudiences(); !slices.Equal(got, []string{value}) {
		t.Fatalf("InboundAudiences() = %v, want [%s]", got, value)
	}
}

func TestInit_LoadsAnAudienceFileThatAppearsLater(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client-id.txt")
	p := NewJWTValidation()
	configureWithAudienceFile(t, p, path)
	if p.Ready() {
		t.Fatal("Ready() = true before the audience file exists")
	}
	waitForAudience(t, p, path, "late-aud")
}

func TestInit_LoadsAnAudienceFileThatWasEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client-id.txt")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	p := NewJWTValidation()
	configureWithAudienceFile(t, p, path)
	if p.Ready() {
		t.Fatal("Ready() = true with an empty audience file")
	}
	waitForAudience(t, p, path, "late-aud")
}

func TestInit_DoesNotPollWithALiteralAudience(t *testing.T) {
	p := NewJWTValidation()
	raw := []byte(`{"issuer":"http://ex","jwks_url":"http://127.0.0.1:1/certs","audience":"a","audience_file":"` +
		filepath.Join(t.TempDir(), "missing") + `"}`)
	if err := p.Configure(raw); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	if err := p.Init(context.Background()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if p.bgCancel.Load() != nil {
		t.Fatal("Init started a poller although audience is set")
	}
}
