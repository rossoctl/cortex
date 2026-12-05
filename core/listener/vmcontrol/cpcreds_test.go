package vmcontrol

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/rossoctl/cortex/core/tlsbridge"
	"time"
)

// credServer is a fake credential control plane: an httptest TLS server that
// records the last request and answers what the test armed.
type credServer struct {
	srv    *httptest.Server
	caFile string
	token  string
	// mu guards the fields below: the handler runs on its own goroutine,
	// and one handler can still be running when the test reads or re-arms.
	mu       sync.Mutex
	gotReq   *http.Request
	gotBody  map[string]string
	gotToken string
	reply    func(w http.ResponseWriter, r *http.Request)
}

func newCredServer(t *testing.T) *credServer {
	t.Helper()
	var cs *credServer
	cs = &credServer{srv: httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
		}
		cs.mu.Lock()
		cs.gotReq = r
		cs.gotBody = map[string]string{}
		_ = json.Unmarshal(body, &cs.gotBody)
		cs.gotToken = r.Header.Get("Authorization")
		reply := cs.reply
		cs.mu.Unlock()
		if reply != nil {
			reply(w, r)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"no_credential"}`))
	}))}
	t.Cleanup(cs.srv.Close)
	// The CA the client must trust: the test server's own certificate, as
	// CredentialSettings.CA would carry it.
	dir := t.TempDir()
	cs.caFile = filepath.Join(dir, "api-ca.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cs.srv.Certificate().Raw})
	if err := os.WriteFile(cs.caFile, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return cs
}

// client builds a CredClient against the fake server.
func (cs *credServer) client(t *testing.T, mutate func(*CredentialSettings)) *CredClient {
	t.Helper()
	dir := t.TempDir()
	token := "sekrit-token"
	if err := os.WriteFile(filepath.Join(dir, "token"), []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	cs.token = token
	s := CredentialSettings{
		URL:       cs.srv.URL,
		TokenFile: filepath.Join(dir, "token"),
		CA:        cs.caFile,
	}
	if mutate != nil {
		mutate(&s)
	}
	c, err := NewCredClient(s)
	if err != nil {
		t.Fatalf("NewCredClient: %v", err)
	}
	return c
}

func (cs *credServer) armOK(reply string) {
	cs.setReply(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, reply) })
}

// setReply arms the answer; the handler reads it under mu.
func (cs *credServer) setReply(f func(w http.ResponseWriter, r *http.Request)) {
	cs.mu.Lock()
	cs.reply = f
	cs.mu.Unlock()
}

// last returns the last request the server took.
func (cs *credServer) last() (*http.Request, map[string]string, string) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.gotReq, cs.gotBody, cs.gotToken
}

const okReply = `{"subject":"sbj-1","ttlSeconds":42,"credentials":[
 {"name":"api-key","port":443,"pathPrefix":"/v1","headers":[{"name":"X-Api-Key","value":"k1"}],"expiresAt":"2031-01-02T03:04:05Z"},
 {"name":"other","port":8443,"pathPrefix":"","headers":[{"name":"Authorization","value":"Bearer a"},{"name":"X-Extra","value":"e"}],"expiresAt":"2031-06-07T08:09:10Z"}
]}`

// The request is POST <URL>/v1/egress/credential with the session and host
// as JSON, and the token file's contents as the bearer token.
func TestCredLookupRequestShape(t *testing.T) {
	cs := newCredServer(t)
	cs.armOK(okReply)
	c := cs.client(t, nil)
	creds, ttl, err := c.Lookup(context.Background(), "sess-1", "api.test")
	if err != nil {
		t.Fatal(err)
	}
	gotReq, gotBody, gotToken := cs.last()
	if gotReq.Method != "POST" || gotReq.URL.Path != "/v1/egress/credential" {
		t.Errorf("request = %s %s, want POST /v1/egress/credential", gotReq.Method, gotReq.URL.Path)
	}
	if gotBody["sandbox"] != "sess-1" || gotBody["host"] != "api.test" {
		t.Errorf("body = %v, want sandbox=sess-1 host=api.test", gotBody)
	}
	if gotToken != "Bearer "+cs.token {
		t.Errorf("authorization = %q, want the token file contents", gotToken)
	}
	if ttl != 42*time.Second {
		t.Errorf("ttl = %v, want 42s", ttl)
	}
	if len(creds) != 2 {
		t.Fatalf("credentials = %d, want 2", len(creds))
	}
	want := Credential{
		Name: "api-key", Port: 443, PathPrefix: "/v1",
		Headers:   []Header{{Name: "X-Api-Key", Value: "k1"}},
		ExpiresAt: time.Date(2031, 1, 2, 3, 4, 5, 0, time.UTC),
		Subject:   "sbj-1",
	}
	if !reflect.DeepEqual(creds[0], want) {
		t.Errorf("credential[0] = %+v, want %+v", creds[0], want)
	}
	if creds[1].Subject != "sbj-1" || creds[1].Port != 8443 || len(creds[1].Headers) != 2 {
		t.Errorf("credential[1] = %+v", creds[1])
	}
}

// The token file is read once at construction; a read failure then is a
// expiresAt is optional: absent or null means the credential does not lapse
// (moca's own client parses it the same way).
func TestCredLookupExpiresAtOptional(t *testing.T) {
	for name, reply := range map[string]string{
		"absent": `{"subject":"s","ttlSeconds":10,"credentials":[{"name":"n","port":443,"pathPrefix":"","headers":[{"name":"X-A","value":"v"}]}]}`,
		"null":   `{"subject":"s","ttlSeconds":10,"credentials":[{"name":"n","port":443,"pathPrefix":"","headers":[{"name":"X-A","value":"v"}],"expiresAt":null}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			cs := newCredServer(t)
			cs.armOK(reply)
			c := cs.client(t, nil)
			creds, _, err := c.Lookup(context.Background(), "s", "h.test")
			if err != nil {
				t.Fatalf("lookup: %v", err)
			}
			if !creds[0].ExpiresAt.IsZero() {
				t.Errorf("ExpiresAt = %v, want zero (no expiry)", creds[0].ExpiresAt)
			}
		})
	}
}

// construction error.
func TestCredClientTokenFileReadOnce(t *testing.T) {
	cs := newCredServer(t)
	cs.armOK(okReply)
	c := cs.client(t, nil)
	if _, _, err := c.Lookup(context.Background(), "s", "h.test"); err != nil {
		t.Fatal(err)
	}
	// Replace the token file's contents: the client keeps the first read.
	if err := os.WriteFile(c.settings.TokenFile, []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Lookup(context.Background(), "s", "h.test"); err != nil {
		t.Fatalf("second lookup: %v", err)
	}
	if _, _, gotToken := cs.last(); gotToken != "Bearer "+cs.token {
		t.Errorf("authorization = %q, want the first read", gotToken)
	}

	if _, err := NewCredClient(CredentialSettings{URL: "https://creds.test", TokenFile: filepath.Join(t.TempDir(), "missing")}); err == nil {
		t.Error("missing token file: want a construction error")
	}
}

// A 404 with moca's codes is a typed not-found with its TTL; anything else
// is an error.
func TestCredLookupNotFound(t *testing.T) {
	cs := newCredServer(t)
	c := cs.client(t, nil)
	cs.setReply(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":"no_credential"}`)
	})
	creds, _, err := c.Lookup(context.Background(), "s", "h.test")
	var nf *NotFound
	if !errors.As(err, &nf) || creds != nil {
		t.Fatalf("no_credential: %v, %v; want a typed not-found", creds, err)
	}
	if nf.Code != "no_credential" || nf.TTL != 60*time.Second {
		t.Errorf("no_credential: code=%q ttl=%v, want the 60s default", nf.Code, nf.TTL)
	}
	// A ttlSeconds in the reply wins, clamped to 5-300 s.
	for _, tc := range []struct{ in, want time.Duration }{
		{1 * time.Second, 5 * time.Second}, {301 * time.Second, 300 * time.Second}, {77 * time.Second, 77 * time.Second},
	} {
		cs.setReply(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintf(w, `{"error":"no_credential","ttlSeconds":%d}`, int(tc.in/time.Second))
		})
		if _, _, err := c.Lookup(context.Background(), "s", "h.test"); err == nil {
			t.Fatal("want not-found")
		} else if e, ok := err.(*NotFound); !ok || e.TTL != tc.want {
			t.Errorf("ttlSeconds=%v: ttl = %v, want %v", tc.in, e.TTL, tc.want)
		}
	}
	cs.setReply(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":"sandbox_not_found"}`)
	})
	if _, _, err := c.Lookup(context.Background(), "s", "h.test"); err == nil {
		t.Fatal("want not-found")
	} else if e, ok := err.(*NotFound); !ok || e.TTL != 5*time.Second {
		t.Errorf("sandbox_not_found: ttl = %v, want 5s", e.TTL)
	}
	cs.setReply(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":"sandbox_not_found","ttlSeconds":9}`)
	})
	if _, _, err := c.Lookup(context.Background(), "s", "h.test"); err == nil {
		t.Fatal("want not-found")
	} else if e, ok := err.(*NotFound); !ok || e.TTL != 9*time.Second {
		t.Errorf("sandbox_not_found ttlSeconds=9: ttl = %v", e.TTL)
	}
	for _, bad := range []string{`{"error":"other"}`, `not json`, ``} {
		cs.setReply(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, bad)
		})
		if _, _, err := c.Lookup(context.Background(), "s", "h.test"); err == nil || errors.As(err, &nf) {
			t.Errorf("404 body %q: err = %v, want a plain error", bad, err)
		}
	}
}

// Client hardening: scheme, URL shape, TLS floor, redirects, reply limit,
// CA replacement, timeout. Each rule is one construction or lookup refusal.
func TestCredClientHardening(t *testing.T) {
	cs := newCredServer(t)
	cs.armOK(okReply)

	// The CA replaces the system roots: the test server's own CA file makes
	// it verify, a wrong one does not. (A second httptest server shares the
	// same built-in test certificate, so mint a distinct one.)
	wrong := filepath.Join(t.TempDir(), "wrong.pem")
	wrongPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: selfSignedCert(t)})
	if err := os.WriteFile(wrong, wrongPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewCredClient(CredentialSettings{URL: cs.srv.URL, TokenFile: cs.tokenFile(t), CA: wrong}); err != nil {
		t.Fatalf("a valid CA must parse: %v", err)
	}
	c := cs.client(t, func(s *CredentialSettings) { s.CA = wrong })
	if _, _, err := c.Lookup(context.Background(), "s", "h.test"); err == nil {
		t.Error("wrong CA: lookup verified, want a TLS failure")
	}
	// No CA: the system roots do not trust the test server.
	c = cs.client(t, func(s *CredentialSettings) { s.CA = "" })
	if _, _, err := c.Lookup(context.Background(), "s", "h.test"); err == nil {
		t.Error("no CA: lookup verified with system roots, want a TLS failure")
	}

	// Scheme and URL shape.
	if _, err := NewCredClient(CredentialSettings{URL: "http://creds.test:9", TokenFile: cs.tokenFile(t)}); err == nil {
		t.Error("http to a non-loopback host: want a construction error")
	}
	for _, u := range []string{
		"http://example.com", "https://u:p@example.com", "https://example.com/",
		"https://example.com/v1", "https://example.com/?q", "https://example.com/#f",
		"", "ftp://example.com", "https://",
	} {
		if _, err := NewCredClient(CredentialSettings{URL: u, TokenFile: cs.tokenFile(t)}); err == nil {
			t.Errorf("URL %q: want a construction error", u)
		}
	}
	// Plain http to 127.0.0.1 is allowed.
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, okReply)
	}))
	t.Cleanup(plain.Close)
	if _, err := NewCredClient(CredentialSettings{URL: plain.URL, TokenFile: cs.tokenFile(t)}); err != nil {
		t.Errorf("http to 127.0.0.1: %v, want allowed", err)
	}

	// No redirects.
	cs.setReply(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/egress/credential" {
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, okReply)
	})
	c = cs.client(t, nil)
	if _, _, err := c.Lookup(context.Background(), "s", "h.test"); err == nil {
		t.Error("redirect followed, want refused")
	}
	cs.armOK(okReply)

	// A reply past 1 MiB is an error, not a parse of a truncated body.
	cs.setReply(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"padding":"%s"}`, strings.Repeat("x", 1<<20+64))
	})
	c = cs.client(t, nil)
	if _, _, err := c.Lookup(context.Background(), "s", "h.test"); err == nil {
		t.Error("oversized reply: want an error")
	}
	cs.armOK(okReply)

	// Timeout: the default is 3 s; a shorter one bounds the request.
	// timing: the timeout is the behavior under test — a blocked server and
	// a bounded client; the assertion is the error, not the elapsed time.
	c = cs.client(t, func(s *CredentialSettings) { s.Timeout = 50 * time.Millisecond })
	block := make(chan struct{})
	cs.setReply(func(_ http.ResponseWriter, _ *http.Request) { <-block })
	t.Cleanup(func() { close(block) })
	if _, _, err := c.Lookup(context.Background(), "s", "h.test"); err == nil {
		t.Error("slow server: want a timeout error")
	}
	if c.hc.Timeout != 50*time.Millisecond {
		t.Errorf("client timeout = %v, want the setting", c.hc.Timeout)
	}
	c = cs.client(t, nil)
	if c.hc.Timeout != 3*time.Second {
		t.Errorf("default timeout = %v, want 3 s", c.hc.Timeout)
	}

	// TLS 1.2 minimum, no proxy.
	if c := cs.client(t, nil); c.hc.Transport.(*http.Transport).TLSClientConfig.MinVersion != tls.VersionTLS12 {
		t.Error("TLS min version below 1.2")
	} else if c.hc.Transport.(*http.Transport).Proxy != nil {
		t.Error("transport has a proxy")
	}

	// A non-200, non-404 status is an error.
	cs.setReply(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
	if _, _, err := c.Lookup(context.Background(), "s", "h.test"); err == nil {
		t.Error("500: want an error")
	}
}

// Each per-credential rule is one refusal; a reply that breaks one is an
// error and its credentials are not returned.
func TestCredLookupCredentialRules(t *testing.T) {
	cs := newCredServer(t)
	c := cs.client(t, nil)
	cred := func(mutate func(m map[string]any)) string {
		m := map[string]any{
			"name": "n", "port": 443, "pathPrefix": "",
			"headers":   []map[string]string{{"name": "X-A", "value": "v"}},
			"expiresAt": "2031-01-02T03:04:05Z",
		}
		if mutate != nil {
			mutate(m)
		}
		b, _ := json.Marshal([]any{m})
		return `{"subject":"s","ttlSeconds":10,"credentials":` + string(b) + `}`
	}
	cs.armOK(cred(nil))
	if _, _, err := c.Lookup(context.Background(), "s", "h.test"); err != nil {
		t.Fatalf("valid credential: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(m map[string]any)
	}{
		{"no headers", func(m map[string]any) { m["headers"] = []map[string]string{} }},
		{"five headers", func(m map[string]any) {
			m["headers"] = []map[string]string{{"name": "X-A", "value": "v"}, {"name": "X-B", "value": "v"}, {"name": "X-C", "value": "v"}, {"name": "X-D", "value": "v"}, {"name": "X-E", "value": "v"}}
		}},
		{"header name with a space", func(m map[string]any) {
			m["headers"] = []map[string]string{{"name": "X A", "value": "v"}}
		}},
		{"header name with an underscore", func(m map[string]any) {
			m["headers"] = []map[string]string{{"name": "X_A", "value": "v"}}
		}},
		{"header name too long", func(m map[string]any) {
			m["headers"] = []map[string]string{{"name": "X-" + strings.Repeat("a", 64), "value": "v"}}
		}},
		{"empty header name", func(m map[string]any) {
			m["headers"] = []map[string]string{{"name": "", "value": "v"}}
		}},
		{"duplicate header names, different case", func(m map[string]any) {
			m["headers"] = []map[string]string{{"name": "X-A", "value": "v"}, {"name": "x-a", "value": "w"}}
		}},
		{"proxy connection prefix", func(m map[string]any) {
			m["headers"] = []map[string]string{{"name": "Proxy-Authorization", "value": "v"}}
		}},
		{"x-moca prefix", func(m map[string]any) {
			m["headers"] = []map[string]string{{"name": "X-Moca-Trace", "value": "v"}}
		}},
		{"refused header connection", func(m map[string]any) {
			m["headers"] = []map[string]string{{"name": "Connection", "value": "close"}}
		}},
		{"refused header content-length, case-insensitive", func(m map[string]any) {
			m["headers"] = []map[string]string{{"name": "content-length", "value": "5"}}
		}},
		{"refused header host", func(m map[string]any) {
			m["headers"] = []map[string]string{{"name": "Host", "value": "h"}}
		}},
		{"refused header transfer-encoding", func(m map[string]any) {
			m["headers"] = []map[string]string{{"name": "Transfer-Encoding", "value": "chunked"}}
		}},
		{"refused header te", func(m map[string]any) {
			m["headers"] = []map[string]string{{"name": "Te", "value": "trailers"}}
		}},
		{"refused header trailer", func(m map[string]any) {
			m["headers"] = []map[string]string{{"name": "Trailer", "value": "x"}}
		}},
		{"refused header upgrade", func(m map[string]any) {
			m["headers"] = []map[string]string{{"name": "Upgrade", "value": "websocket"}}
		}},
		{"CR in value", func(m map[string]any) {
			m["headers"] = []map[string]string{{"name": "X-A", "value": "a\rb"}}
		}},
		{"LF in value", func(m map[string]any) {
			m["headers"] = []map[string]string{{"name": "X-A", "value": "a\nb"}}
		}},
		{"NUL in value", func(m map[string]any) {
			m["headers"] = []map[string]string{{"name": "X-A", "value": "a\x00b"}}
		}},
		{"port 0", func(m map[string]any) { m["port"] = 0 }},
		{"port negative", func(m map[string]any) { m["port"] = -1 }},
		{"port past 65535", func(m map[string]any) { m["port"] = 65536 }},
		{"pathPrefix without a leading slash", func(m map[string]any) { m["pathPrefix"] = "a" }},
		{"pathPrefix with a trailing slash", func(m map[string]any) { m["pathPrefix"] = "/a/" }},
		{"pathPrefix with an empty segment", func(m map[string]any) { m["pathPrefix"] = "//" }},
		{"pathPrefix with an inner empty segment", func(m map[string]any) { m["pathPrefix"] = "/a//b" }},
		{"pathPrefix with a bad segment character", func(m map[string]any) { m["pathPrefix"] = "/a/b c" }},
		{"expiresAt not RFC 3339", func(m map[string]any) { m["expiresAt"] = "tomorrow" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cs.armOK(cred(tc.mutate))
			creds, _, err := c.Lookup(context.Background(), "s", "h.test")
			if err == nil {
				t.Fatalf("got credentials %+v, want an error", creds)
			}
			// No credential value, name or subject in the error.
			for _, secret := range []string{"sekrit", "sbj-1", "api-key", "k1", "Bearer a"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("error %q names a credential value %q", err, secret)
				}
			}
		})
	}
	// The two allowed pathPrefix spellings besides a plain segment list.
	for _, pp := range []string{"", "/", "/a", "/a/b", "/a.b-c_d"} {
		cs.armOK(cred(func(m map[string]any) { m["pathPrefix"] = pp }))
		if _, _, err := c.Lookup(context.Background(), "s", "h.test"); err != nil {
			t.Errorf("pathPrefix %q: %v", pp, err)
		}
	}
}

// selfSignedCert mints a certificate unrelated to any test server's.
func selfSignedCert(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(7), DNSNames: []string{"wrong.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

// tokenFile writes a fresh token file and returns its path.
func (cs *credServer) tokenFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte("sekrit-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// leafCAFiles writes a fresh leaf-signing CA pair and returns its paths.
func leafCAFiles(t *testing.T) (cert, key string) {
	t.Helper()
	dir := t.TempDir()
	cert, key = filepath.Join(dir, "ca.crt"), filepath.Join(dir, "ca.key")
	if _, err := tlsbridge.NewGeneratedFileSource(cert, key, filepath.Join(dir, "trust.pem")); err != nil {
		t.Fatalf("write the leaf CA: %v", err)
	}
	return cert, key
}

// Registry.SetCredentials constructs the client once: the settings reach the
// driver's construction path, and a bad setting is a construction error.
func TestRegistrySetCredentials(t *testing.T) {
	cs := newCredServer(t)
	reg := NewRegistry(nil, nil, Limits{})
	if reg.creds != nil {
		t.Fatal("registry starts without credentials")
	}
	if err := reg.SetCredentials(CredentialSettings{URL: "https://creds.test", TokenFile: filepath.Join(t.TempDir(), "missing")}); err == nil {
		t.Error("bad settings: want a construction error")
	}
	// The URL without a leaf CA cannot intercept: a construction error.
	if err := reg.SetCredentials(CredentialSettings{URL: cs.srv.URL, TokenFile: cs.tokenFile(t), CA: cs.caFile}); err == nil {
		t.Error("no leaf CA: want a construction error")
	}
	cert, key := leafCAFiles(t)
	if err := reg.SetCredentials(CredentialSettings{URL: cs.srv.URL, TokenFile: cs.tokenFile(t), CA: cs.caFile, LeafCACertFile: cert, LeafCAKeyFile: key}); err != nil {
		t.Fatalf("good settings: %v", err)
	}
	if reg.creds == nil {
		t.Error("registry holds no client after SetCredentials")
	}
	if reg.itls == nil {
		t.Error("registry holds no interception TLS after SetCredentials")
	}
}
