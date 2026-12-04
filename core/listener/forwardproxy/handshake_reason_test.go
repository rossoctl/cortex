package forwardproxy

import (
	"crypto/tls"
	"errors"
	"net"
	"testing"

	"github.com/rossoctl/cortex/core/pipeline"
)

// alertHandshakeErr runs a real server handshake against a client that sends one fatal
// alert record, so the error has the exact shape and wrapping crypto/tls gives it.
func alertHandshakeErr(t *testing.T, alert byte) error {
	t.Helper()
	srv, cli := net.Pipe()
	defer srv.Close()
	go func() {
		defer cli.Close()
		_, _ = cli.Write([]byte{0x15, 0x03, 0x03, 0x00, 0x02, 0x02, alert})
	}()
	err := tls.Server(srv, &tls.Config{}).Handshake()
	if err == nil {
		t.Fatalf("alert %d: handshake succeeded", alert)
	}
	return err
}

func TestHandshakeFailureReason(t *testing.T) {
	cases := []struct {
		name  string
		alert byte
		want  pipeline.TunnelReason
	}{
		{"bad_certificate", 42, pipeline.TunnelClientRejectedCA},
		{"unsupported_certificate", 43, pipeline.TunnelClientRejectedCA},
		{"certificate_revoked", 44, pipeline.TunnelClientRejectedCA},
		{"certificate_expired", 45, pipeline.TunnelClientRejectedCA},
		{"certificate_unknown (BoringSSL)", 46, pipeline.TunnelClientRejectedCA},
		{"unknown_ca", 48, pipeline.TunnelClientRejectedCA},
		{"handshake_failure", 40, pipeline.TunnelHandshakeFailed},
		{"bad_record_mac", 20, pipeline.TunnelHandshakeFailed},
		{"illegal_parameter", 47, pipeline.TunnelHandshakeFailed},
		{"access_denied", 49, pipeline.TunnelHandshakeFailed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := alertHandshakeErr(t, c.alert)
			if got := handshakeFailureReason(err); got != c.want {
				t.Errorf("handshakeFailureReason(%q) = %q, want %q", err, got, c.want)
			}
		})
	}

	// Text alone is not an alert: only a received alert is the peer refusing us.
	if got := handshakeFailureReason(errors.New("local error: tls: unknown certificate")); got != pipeline.TunnelHandshakeFailed {
		t.Errorf("a local error read as %q", got)
	}
	if got := handshakeFailureReason(nil); got != "" {
		t.Errorf("nil read as %q", got)
	}
}
