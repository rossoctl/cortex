package tlsbridge

import (
	"crypto/tls"
	"errors"
	"net"
	"strings"
	"time"
)

// handshakeTimeout bounds the server-side TLS handshake against the agent so a
// stalled/malicious client cannot pin the serving goroutine indefinitely.
const handshakeTimeout = 10 * time.Second

// Terminator wraps a sniffed client conn as a tls.Server, using the Minter to
// forge a per-SNI leaf. ALPN offers h2 + http/1.1.
type Terminator struct {
	minter *Minter
}

func NewTerminator(m *Minter) *Terminator { return &Terminator{minter: m} }

// ErrSNIMismatch is Terminate refusing a ClientHello whose SNI names a host other
// than the one it was given.
var ErrSNIMismatch = errors.New("tls-bridge: SNI does not name the CONNECT host")

// Terminate completes the server-side TLS handshake against the agent. host is
// the dialed name/IP, used to mint when the ClientHello carries no SNI. With
// exactSNI, a ClientHello whose SNI names another host fails with ErrSNIMismatch.
// With http1Only, ALPN offers http/1.1 alone: moca's VM connections speak
// HTTP/1.1 only, and offering h2 would strand an h2-capable guest that
// negotiates it and is then refused — pinned to 1.1 the client falls back on
// its own (moca's intercept.go does the same).
func (t *Terminator) Terminate(client net.Conn, host string, exactSNI, http1Only bool) (*tls.Conn, error) {
	protos := []string{"h2", "http/1.1"}
	if http1Only {
		protos = []string{"http/1.1"}
	}
	cfg := &tls.Config{
		NextProtos: protos,
		GetCertificate: func(chi *tls.ClientHelloInfo) (*tls.Certificate, error) {
			if exactSNI && chi.ServerName != "" && !sameHost(chi.ServerName, host) {
				return nil, ErrSNIMismatch
			}
			if chi.ServerName != "" {
				return t.minter.GetCertificateForHost(chi.ServerName)
			}
			return t.minter.GetCertificateForHost(host)
		},
	}
	conn := tls.Server(client, cfg)
	// Bound the handshake; clear the deadline on success so it does not leak
	// into the served-connection (keep-alive) lifetime.
	_ = conn.SetDeadline(time.Now().Add(handshakeTimeout))
	if err := conn.Handshake(); err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

// GuestTLSOptions configures TerminateGuest for a bound tunnel's guest side.
type GuestTLSOptions struct {
	// Certificate mints or fetches the leaf for the name the handshake settled
	// on: the SNI when present, else the CONNECT host (an IP literal).
	Certificate func(host string) (*tls.Certificate, error)
	NextProtos  []string
	MinVersion  uint16
}

// TerminateGuest completes the server-side TLS handshake against the guest of a
// bound tunnel. authority is the CONNECT's host or host:port; its port, when
// present, is dropped before the SNI rule and the minted name use it. Unlike
// Terminate, the SNI rule is fixed: a non-empty SNI must sameHost-match the
// host, and an empty SNI is allowed only when the host is an IP literal — for a
// name there is no telling which host the guest means.
// The handshake is bounded by handshakeTimeout; the deadline is cleared on success.
func TerminateGuest(client net.Conn, authority string, o GuestTLSOptions) (*tls.Conn, error) {
	host := stripPort(authority)
	cfg := &tls.Config{
		NextProtos: o.NextProtos,
		MinVersion: o.MinVersion,
		GetCertificate: func(chi *tls.ClientHelloInfo) (*tls.Certificate, error) {
			name := host
			if chi.ServerName != "" {
				if !sameHost(chi.ServerName, host) {
					return nil, ErrSNIMismatch
				}
				name = chi.ServerName
			} else if net.ParseIP(host) == nil {
				return nil, ErrSNIMismatch
			}
			if o.Certificate == nil {
				return nil, errors.New("tls-bridge: no certificate source for a guest tunnel")
			}
			return o.Certificate(name)
		},
	}
	conn := tls.Server(client, cfg)
	// Bound the handshake; clear the deadline on success so it does not leak
	// into the served-connection (keep-alive) lifetime.
	_ = conn.SetDeadline(time.Now().Add(handshakeTimeout))
	if err := conn.Handshake(); err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

// stripPort removes a ":port" suffix, if any, from an authority string.
func stripPort(authority string) string {
	if h, _, err := net.SplitHostPort(authority); err == nil {
		return h
	}
	return authority
}

// sameHost compares two host names as DNS does: case-insensitively, with a
// trailing dot ignored. The comparison is textual: an IP never matches a name.
func sameHost(a, b string) bool {
	return strings.EqualFold(strings.TrimSuffix(a, "."), strings.TrimSuffix(b, "."))
}
