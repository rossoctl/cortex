package vmcontrol

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"

	"github.com/rossoctl/cortex/core/listener/httpx"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/tlsbridge"
)

// Moca's refusal codes for the interception path (#2088). They ride
// X-Moca-Egress-Error and land in the audit line's decision.
const (
	CodeCredentialUnavailable = "credential_unavailable"
	CodeLeafUnavailable       = "leaf_unavailable"
	CodeCredentialRevoked     = "credential_revoked"
	CodePlaintextCredential   = "plaintext_credential"
	CodeUpstreamUnreachable   = "upstream_unreachable"
)

// interceptTLS is the driver's TLS configuration for every intercepted
// connection, built once per driver in SetCredentials: the leaf minter over
// moca's signing CA (MOCA_EGRESS_CA_CERT_FILE/_KEY_FILE) and the roots that
// verify upstreams (the system roots plus MOCA_EGRESS_UPSTREAM_CA).
type interceptTLS struct {
	minter  *tlsbridge.Minter
	rootCAs *x509.CertPool
}

// newInterceptTLS loads moca's CA settings. The leaf CA is required — the
// credential URL without a CA cannot mint the leaf the guest must trust, so
// its absence or an unusable pair is a construction error and fails the boot.
func newInterceptTLS(s CredentialSettings) (*interceptTLS, error) {
	src, err := tlsbridge.NewFileSource(s.LeafCACertFile, s.LeafCAKeyFile)
	if err != nil {
		return nil, fmt.Errorf("credential settings: the leaf-signing CA is unusable: %w", err)
	}
	roots, err := x509.SystemCertPool()
	if err != nil || roots == nil {
		roots = x509.NewCertPool()
	}
	if s.UpstreamCAFile != "" {
		pem, err := os.ReadFile(s.UpstreamCAFile)
		if err != nil {
			return nil, fmt.Errorf("credential settings: the upstream CA file is unreadable")
		}
		if !roots.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("credential settings: the upstream CA file holds no certificate")
		}
	}
	return &interceptTLS{
		// ClampNotAfter: a leaf never outlives the CA that signed it.
		// RefuseInvalidIssuer: no leaf from a CA that is not valid now.
		minter:  tlsbridge.NewMinter(src, tlsbridge.MinterOpts{ClampNotAfter: true, RefuseInvalidIssuer: true}),
		rootCAs: roots,
	}, nil
}

// vmTunnel is one intercepted guest connection: moca's per-connection
// injection state (which path prefix injected on an earlier request) plus the
// pieces a Tunnel needs. The credentials are re-read from the cache on each
// request, so a revocation lands on the next request of the connection.
type vmTunnel struct {
	sid   string
	host  string
	port  int
	cache *CredCache
	itls  *interceptTLS

	mu       sync.Mutex
	injected map[string]injectedCred // path prefixes that injected on an earlier request, with the credential each used
}

// injectedCred remembers the credential a path prefix injected, so a later
// revocation can name it on the audit line.
type injectedCred struct{ name, sub string }

// outboundNote is what vmTunnel.Outbound hands the core for one decrypted
// request; vmBinding.Record reads it back from RequestOutcome.Note (#2089).
// The core treats it as opaque.
type outboundNote struct {
	code       string // Outbound's own refusal code, "" when it injected or passed the request through
	credential string // the injected credential's name, or the revoked one's
	sub        string // that credential's subject
	revoked    bool   // an earlier injection on this connection was revoked
}

func (t *vmTunnel) TLS() pipeline.TunnelTLS {
	return pipeline.TunnelTLS{
		Certificate: t.itls.minter.GetCertificateForHost,
		NextProtos:  []string{"http/1.1"},
		RootCAs:     t.itls.rootCAs,
		MinVersion:  tls.VersionTLS12,
	}
}

// Outbound applies moca's injection rules to one decrypted request, as the
// last step before the upstream send. ok false means it has answered w and
// the core sends nothing. The note tells Record which credential was
// injected, or which rule refused (#2089).
func (t *vmTunnel) Outbound(w http.ResponseWriter, r *http.Request) (any, bool) {
	creds, err := t.cache.Get(r.Context(), t.sid, t.host)
	if err != nil {
		t.refuse(w, http.StatusServiceUnavailable, CodeCredentialUnavailable, false)
		return outboundNote{code: CodeCredentialUnavailable}, false
	}
	var portCreds []Credential
	for _, c := range creds {
		if c.Port == t.port {
			portCreds = append(portCreds, c)
		}
	}
	raw := rawPath(r)
	// Path confusion: a scoped credential must not be tricked into another
	// resource by the raw path's spelling.
	for _, c := range portCreds {
		if c.PathPrefix != "/" && confusedPath(raw) {
			t.refuse(w, http.StatusBadRequest, CodeBadRequest, false)
			return outboundNote{code: CodeBadRequest}, false
		}
	}
	t.mu.Lock()
	for prefix, c := range t.injected {
		if !hasPrefix(portCreds, prefix) {
			t.mu.Unlock()
			// Revocation: no fall back to "/" or any other prefix.
			t.refuse(w, http.StatusUnauthorized, CodeCredentialRevoked, true)
			return outboundNote{revoked: true, credential: c.name, sub: c.sub}, false
		}
	}
	var best *Credential
	for i := range portCreds {
		c := &portCreds[i]
		if prefixMatches(raw, c.PathPrefix) && (best == nil || len(c.PathPrefix) > len(best.PathPrefix)) {
			best = c
		}
	}
	if best != nil {
		t.injected[best.PathPrefix] = injectedCred{name: best.Name, sub: best.Subject}
	}
	t.mu.Unlock()
	if best == nil {
		return nil, true // no match: the request goes on unchanged
	}
	r.Header.Del("Authorization")
	for _, h := range best.Headers {
		r.Header.Set(h.Name, h.Value)
	}
	return outboundNote{credential: best.Name, sub: best.Subject}, true
}

// refuse answers w in moca's shape; close asks for Connection: close.
func (t *vmTunnel) refuse(w http.ResponseWriter, status int, code string, closeConn bool) {
	if closeConn {
		w.Header().Set("Connection", "close")
	}
	httpx.WriteRejection(w, mocaRefusal(status, code, t.host))
}

// rawPath is r's path as the guest spelled it, where the confusion check and
// the prefix match must both operate.
func rawPath(r *http.Request) string {
	if p := r.URL.EscapedPath(); p != "" {
		return p
	}
	return "/"
}

// confusedPath reports a raw path a scoped credential must not see through:
// moca's set of confusion spellings.
func confusedPath(p string) bool {
	if strings.ContainsAny(p, `\;%#`) || strings.Contains(p, "//") {
		return true
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

// prefixMatches reports whether path falls under prefix, on a / boundary:
// /a/b matches /a/b and /a/b/c but not /a/bc. "" and "/" match every path.
func prefixMatches(path, prefix string) bool {
	if prefix == "" || prefix == "/" {
		return true
	}
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

func hasPrefix(creds []Credential, prefix string) bool {
	for _, c := range creds {
		if c.PathPrefix == prefix {
			return true
		}
	}
	return false
}
