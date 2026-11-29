package validation

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lestrrat-go/jwx/v2/jwa"
	"github.com/lestrrat-go/jwx/v2/jwk"
)

// lazyTestJWKS serves the key set while up is true and HTTP 500 while it is
// false. It counts the JWKS requests.
func lazyTestJWKS(t *testing.T, up *atomic.Bool, requests *atomic.Int32) (*rsa.PrivateKey, *httptest.Server) {
	t.Helper()
	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pubJWK, err := jwk.FromRaw(privKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pubJWK.Set(jwk.KeyIDKey, "test-key-1")
	pubJWK.Set(jwk.AlgorithmKey, jwa.RS256)
	keySet := jwk.NewSet()
	keySet.AddKey(pubJWK)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		if !up.Load() {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(keySet)
	}))
	t.Cleanup(srv.Close)
	return privKey, srv
}

func lazyTestToken(t *testing.T, privKey *rsa.PrivateKey) string {
	return signToken(t, privKey, map[string]interface{}{
		"iss": "http://test-issuer",
		"aud": []string{"a"},
		"exp": time.Now().Add(5 * time.Minute).Unix(),
	})
}

func TestLazyJWKSVerifier_RetriesAfterAFailedFirstFetch(t *testing.T) {
	var up atomic.Bool
	var requests atomic.Int32
	privKey, srv := lazyTestJWKS(t, &up, &requests)
	token := lazyTestToken(t, privKey)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	v := NewLazyJWKSVerifier(srv.URL, "http://test-issuer")
	if _, err := v.Verify(ctx, token, []string{"a"}); err == nil {
		t.Fatal("first Verify: got no error while the JWKS endpoint answers 500")
	}

	up.Store(true)
	claims, err := v.Verify(ctx, token, []string{"a"})
	if err != nil {
		t.Fatalf("second Verify after the endpoint recovered: %v", err)
	}
	if claims.Issuer != "http://test-issuer" {
		t.Errorf("issuer = %q, want http://test-issuer", claims.Issuer)
	}
}

func TestLazyJWKSVerifier_KeepsTheVerifierAfterSuccess(t *testing.T) {
	var up atomic.Bool
	up.Store(true)
	var requests atomic.Int32
	privKey, srv := lazyTestJWKS(t, &up, &requests)
	token := lazyTestToken(t, privKey)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	v := NewLazyJWKSVerifier(srv.URL, "http://test-issuer")
	for i := range 2 {
		if _, err := v.Verify(ctx, token, []string{"a"}); err != nil {
			t.Fatalf("Verify %d: %v", i+1, err)
		}
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("JWKS requests = %d, want 1", n)
	}
}

// The key cache must outlive the request that started it: its fetch
// goroutines end with their ctx, and a refresh after a key rotation needs them.
func TestLazyJWKSVerifier_CacheOutlivesTheFirstRequest(t *testing.T) {
	var up atomic.Bool
	up.Store(true)
	var requests atomic.Int32
	privKey, srv := lazyTestJWKS(t, &up, &requests)
	token := lazyTestToken(t, privKey)

	v := NewLazyJWKSVerifier(srv.URL, "http://test-issuer")
	t.Cleanup(v.Close)
	reqCtx, endRequest := context.WithCancel(context.Background())
	if _, err := v.Verify(reqCtx, token, []string{"a"}); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	endRequest()

	// With the cache tied to reqCtx, no fetch worker is left, and this blocks.
	if err := v.inner.fetch(context.Background()); err != nil {
		t.Fatalf("fetch after the first request ended: %v", err)
	}
	if n := requests.Load(); n != 2 {
		t.Errorf("JWKS requests = %d, want 2", n)
	}
}
