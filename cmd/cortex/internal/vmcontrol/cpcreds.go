package vmcontrol

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// CredentialSettings is the moca credential control plane's configuration
// (#2088). A zero URL means credentials are off. The fields hold moca's
// names: MOCA_EGRESS_CREDENTIALS_URL and friends, parsed in cmd/cortex.
type CredentialSettings struct {
	// URL is MOCA_EGRESS_CREDENTIALS_URL; empty = credentials off.
	URL string
	// TokenFile is MOCA_EGRESS_CREDENTIALS_TOKEN_FILE, read once at
	// construction; its contents are the bearer token.
	TokenFile string
	// CA is MOCA_EGRESS_CREDENTIALS_CA and REPLACES the system roots for
	// this client only (MOCA_EGRESS_UPSTREAM_CA adds roots for upstream
	// checks instead — a different setting, parsed in cmd/cortex).
	CA string
	// Timeout is MOCA_EGRESS_CREDENTIALS_TIMEOUT; <=0 means the 3 s default.
	Timeout time.Duration
	// NoneTTL is MOCA_EGRESS_NONE_TTL_S, the not-found TTL; <=0 means the
	// 60 s default, clamped to 5-300 s.
	NoneTTL time.Duration
	// LeafCACertFile and LeafCAKeyFile are MOCA_EGRESS_CA_CERT_FILE and
	// _KEY_FILE, moca's leaf-minting CA, with the file defaults under
	// CREDENTIALS_DIRECTORY. Required with the URL: SetCredentials fails
	// without a usable pair.
	LeafCACertFile string
	LeafCAKeyFile  string
	// UpstreamCAFile is MOCA_EGRESS_UPSTREAM_CA, ADDED to the system roots
	// for upstream checks (the API CA above replaces them instead).
	UpstreamCAFile string
}

// Header is one credential header the control plane names.
type Header struct{ Name, Value string }

// Credential is one credential the control plane returned for a host. The
// subject is the reply's, kept with each credential of that reply.
type Credential struct {
	Name       string
	Port       int    // 1-65535
	PathPrefix string // moca's grammar: "", "/" or "/a/b"
	Headers    []Header
	ExpiresAt  time.Time
	Subject    string
}

// Default credential settings, moca's.
const (
	DefaultCredTimeout = 3 * time.Second
	DefaultNoneTTL     = 60 * time.Second
	// credReplyLimit bounds one reply: 1 MiB, moca's rule.
	credReplyLimit = 1 << 20
	// NotFoundTTL is the TTL of a sandbox_not_found 404.
	NotFoundTTL = 5 * time.Second
)

// NotFound is the typed not-found Lookup returns for moca's 404 codes. It is
// a valid empty result with its own TTL (see the credential cache, #2088
// T5), not a failure.
type NotFound struct {
	Code string
	TTL  time.Duration
}

func (e *NotFound) Error() string {
	return "credential lookup: not found (" + e.Code + ")"
}

// CredClient looks up a session's credentials for a host at moca's
// credential control plane. Built once per driver from CredentialSettings;
// every reply that breaks a hardening rule is an error, never a cached or
// returned result.
type CredClient struct {
	settings CredentialSettings
	token    string
	hc       *http.Client
}

// NewCredClient validates the settings, reads the token file once (a read
// failure is a construction error) and builds the hardened HTTP client.
func NewCredClient(s CredentialSettings) (*CredClient, error) {
	u, err := url.Parse(s.URL)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("credential settings: the URL is not absolute")
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && u.Hostname() == "127.0.0.1":
	default:
		return nil, fmt.Errorf("credential settings: the URL must be https (http only for 127.0.0.1)")
	}
	if u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return nil, fmt.Errorf("credential settings: the URL must carry no path, query, fragment or userinfo")
	}
	if s.Timeout <= 0 {
		s.Timeout = DefaultCredTimeout
	}
	if s.NoneTTL <= 0 {
		s.NoneTTL = DefaultNoneTTL
	}
	s.NoneTTL = clampTTL(s.NoneTTL)
	token, err := os.ReadFile(s.TokenFile)
	if err != nil {
		return nil, fmt.Errorf("credential settings: the token file is unreadable")
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if s.CA != "" {
		pem, err := os.ReadFile(s.CA)
		if err != nil {
			return nil, fmt.Errorf("credential settings: the CA file is unreadable")
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("credential settings: the CA file holds no certificate")
		}
		tlsCfg.RootCAs = pool // replaces the system roots, this client only
	}
	return &CredClient{
		settings: s,
		token:    strings.TrimSpace(string(token)),
		hc: &http.Client{
			Timeout: s.Timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return errors.New("credential control plane: redirect refused")
			},
			Transport: &http.Transport{
				Proxy:               nil,
				TLSClientConfig:     tlsCfg,
				MaxIdleConnsPerHost: 2,
			},
		},
	}, nil
}

func clampTTL(d time.Duration) time.Duration {
	if d < 5*time.Second {
		return 5 * time.Second
	}
	if d > 300*time.Second {
		return 300 * time.Second
	}
	return d
}

type credRequest struct {
	Sandbox string `json:"sandbox"`
	Host    string `json:"host"`
}

type credReply struct {
	Subject     string `json:"subject"`
	TTLSeconds  int64  `json:"ttlSeconds"`
	Credentials []struct {
		Name       string `json:"name"`
		Port       int    `json:"port"`
		PathPrefix string `json:"pathPrefix"`
		Headers    []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"headers"`
		// nil (absent or null) means the credential does not lapse, as in
		// moca's own client.
		ExpiresAt *string `json:"expiresAt"`
	} `json:"credentials"`
}

type notFoundReply struct {
	// The wire field is "error", moca's own client's name for it.
	Code       string `json:"error"`
	TTLSeconds *int64 `json:"ttlSeconds"`
}

// Lookup returns the credentials for (session, host), or a typed error. A
// 404 body {"error":"no_credential"|"sandbox_not_found","ttlSeconds":n} is a
// typed *NotFound, not an error.
func (c *CredClient) Lookup(ctx context.Context, session, host string) ([]Credential, time.Duration, error) {
	body, err := json.Marshal(credRequest{Sandbox: session, Host: host})
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.settings.URL+"/v1/egress/credential", bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("credential lookup: %w", err)
	}
	defer resp.Body.Close()
	// 1 MiB limit: read one byte past it so a reply at the limit is told
	// apart from one over it.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, credReplyLimit+1))
	if err != nil {
		return nil, 0, fmt.Errorf("credential lookup: reading the reply: %w", err)
	}
	if len(raw) > credReplyLimit {
		return nil, 0, errors.New("credential lookup: the reply is over 1 MiB")
	}
	switch {
	case resp.StatusCode == http.StatusOK:
		return c.parseOK(raw)
	case resp.StatusCode == http.StatusNotFound:
		return nil, 0, c.parseNotFound(raw)
	default:
		return nil, 0, fmt.Errorf("credential lookup: status %d", resp.StatusCode)
	}
}

func (c *CredClient) parseOK(raw []byte) ([]Credential, time.Duration, error) {
	var reply credReply
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, 0, errors.New("credential lookup: the reply is not valid JSON")
	}
	creds := make([]Credential, 0, len(reply.Credentials))
	for i, rc := range reply.Credentials {
		cred := Credential{Name: rc.Name, Port: rc.Port, PathPrefix: rc.PathPrefix, Subject: reply.Subject}
		if rc.ExpiresAt != nil {
			expiresAt, err := time.Parse(time.RFC3339, *rc.ExpiresAt)
			if err != nil {
				return nil, 0, fmt.Errorf("credential lookup: credential %d: expiresAt is not RFC 3339", i)
			}
			cred.ExpiresAt = expiresAt
		}
		for _, rh := range rc.Headers {
			cred.Headers = append(cred.Headers, Header{Name: rh.Name, Value: rh.Value})
		}
		if err := validateCredential(cred); err != nil {
			// The error names the rule and the index, never a value:
			// names, values and subjects stay out of errors and logs.
			return nil, 0, fmt.Errorf("credential lookup: credential %d: %w", i, err)
		}
		creds = append(creds, cred)
	}
	return creds, time.Duration(reply.TTLSeconds) * time.Second, nil
}

func (c *CredClient) parseNotFound(raw []byte) error {
	var reply notFoundReply
	if err := json.Unmarshal(raw, &reply); err != nil {
		return errors.New("credential lookup: the 404 body is not valid JSON")
	}
	ttl := 0 * time.Second
	if reply.TTLSeconds != nil && *reply.TTLSeconds > 0 {
		ttl = clampTTL(time.Duration(*reply.TTLSeconds) * time.Second)
	}
	switch reply.Code {
	case "no_credential":
		if ttl == 0 {
			ttl = c.settings.NoneTTL
		}
	case "sandbox_not_found":
		if ttl == 0 {
			ttl = NotFoundTTL
		}
	default:
		return errors.New("credential lookup: the 404 body names an unknown code")
	}
	return &NotFound{Code: reply.Code, TTL: ttl}
}

// refusedHeaderNames is moca's set: a credential may not set these.
var refusedHeaderNames = map[string]bool{
	"connection": true, "content-length": true, "host": true,
	"transfer-encoding": true, "te": true, "trailer": true, "upgrade": true,
}

func validHeaderName(name string) bool {
	if len(name) < 1 || len(name) > 64 {
		return false
	}
	for _, r := range name {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

// validateCredential enforces moca's per-credential rules. Every error names
// the rule, never the value.
func validateCredential(c Credential) error {
	if c.Port < 1 || c.Port > 65535 {
		return errors.New("port is not 1-65535")
	}
	if !validPathPrefix(c.PathPrefix) {
		return errors.New("pathPrefix is not \"\", \"/\" or \"/\" plus segments of letters, digits, dots, underscores and hyphens")
	}
	if len(c.Headers) < 1 || len(c.Headers) > 4 {
		return errors.New("the header count is not 1-4")
	}
	seen := map[string]bool{}
	for _, h := range c.Headers {
		if !validHeaderName(h.Name) {
			return errors.New("a header name is not 1-64 characters of letters, digits and hyphens")
		}
		lower := strings.ToLower(h.Name)
		if seen[lower] {
			return errors.New("a header name appears twice")
		}
		seen[lower] = true
		if strings.HasPrefix(lower, "proxy-") || strings.HasPrefix(lower, "x-moca-") {
			return errors.New("a header name carries a refused prefix")
		}
		if refusedHeaderNames[lower] {
			return errors.New("a header name is in moca's refused set")
		}
		if strings.ContainsAny(h.Value, "\r\n\x00") {
			return errors.New("a header value carries a control character")
		}
	}
	return nil
}

// validPathPrefix: "", "/" or "/" followed by segments of [A-Za-z0-9._-]
// separated by "/", with no trailing "/" and no "//".
func validPathPrefix(p string) bool {
	if p == "" || p == "/" {
		return true
	}
	if !strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") || strings.Contains(p, "//") {
		return false
	}
	for _, seg := range strings.Split(p[1:], "/") {
		for _, r := range seg {
			if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
				return false
			}
		}
	}
	return true
}
