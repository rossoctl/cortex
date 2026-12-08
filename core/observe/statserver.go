package observe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"runtime"
	"strings"
	"time"

	"github.com/rossoctl/cortex/core/auth"
	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/listener/httpx"
	"github.com/rossoctl/cortex/core/listener/httpx/pprofx"
	"github.com/rossoctl/cortex/core/redact"
)

type StatServer struct {
	server *http.Server
}

// StatsProvider returns a fresh *auth.Stats per /stats request. The
// host typically implements this by calling auth.MergeStats over the
// per-plugin stats collected from each pipeline — see
// plugins.CollectStats. Called per HTTP request, so implementations
// should be cheap (a few map copies).
type StatsProvider func() *auth.Stats

// ConfigProvider returns the currently-active *config.Config per
// /config request. Used so the endpoint reflects a hot-reload swap
// performed by core/reloader; for setups without hot-reload the
// host just wraps a captured pointer (`func() *Config { return cfg }`).
type ConfigProvider func() *config.Config

// Option configures a StatServer at construction time.
type Option func(*statServerOpts)

type statServerOpts struct {
	reloadStatus    http.Handler
	pricingTable    http.Handler
	tlsBridgeUnread http.Handler
	tlsBridgeCA     []byte
	pprof           bool
	loopbackOnly    bool
	extraName       string
	extraStats      func() map[string]uint64
}

// WithReloadStatus registers a /reload/status handler (typically the
// Handler returned by a core/reloader.Reloader). Omit when hot-
// reload isn't wired up — the endpoint simply won't exist.
func WithReloadStatus(h http.Handler) Option {
	return func(o *statServerOpts) { o.reloadStatus = h }
}

// WithPricingTable registers a /pricing/table handler (typically the Handler returned
// by a core/cost/pricing.Registry). Omit when pricing isn't wired up.
//
// It answers what a config file cannot: the rates in effect come from the operator's
// `pricing:` section PLUS a table compiled into the binary PLUS any shipped gateway
// discount, so reading the config describes only the part the operator wrote.
func WithPricingTable(h http.Handler) Option {
	return func(o *statServerOpts) { o.pricingTable = h }
}

// WithTLSBridgeUnread registers a /tls-bridge/unread handler (tlsbridge.Engine's
// UnreadHandler): which client programs the TLS bridge is passing through unread, and
// why. Omit when no bridge runs.
func WithTLSBridgeUnread(h http.Handler) Option {
	return func(o *statServerOpts) { o.tlsBridgeUnread = h }
}

// TLSBridgeCAPath is where WithTLSBridgeCA serves the bridge CA's certificate, and
// TLSBridgeCAFingerprintPath its fingerprint: the SHA-256 of the certificate's DER, in
// lowercase hex (CAFingerprint). A client that has a CA of its own compares fingerprints
// first, so it learns whether its CA is the one in force without fetching this one.
const (
	TLSBridgeCAPath            = "/tls-bridge/ca.crt"
	TLSBridgeCAFingerprintPath = "/tls-bridge/ca.sha256"
)

// CAFingerprint is the fingerprint TLSBridgeCAFingerprintPath serves for pemBytes: the
// SHA-256 of the first certificate's DER, lowercase hex. "" when pemBytes holds no
// certificate.
func CAFingerprint(pemBytes []byte) string {
	block, _ := pem.Decode(pemBytes)
	if block == nil || block.Type != "CERTIFICATE" {
		return ""
	}
	sum := sha256.Sum256(block.Bytes)
	return hex.EncodeToString(sum[:])
}

// WithTLSBridgeCA serves the TLS bridge's CA certificate, PEM, at TLSBridgeCAPath, and
// its fingerprint at TLSBridgeCAFingerprintPath. It is
// the certificate only, never the key: the same bytes as ca.crt in tls_bridge.ca_dir,
// which every client of the bridge is handed to trust.
//
// It exists for a client that can reach the proxy but cannot read that file: an agent in
// a sandbox confined to one directory, with the proxy's ca_dir outside it. `cortex exec`
// reads the certificate from here then, rather than asking the user to copy a file.
// Omit when no bridge runs, and the endpoint does not exist.
func WithTLSBridgeCA(pem []byte) Option {
	return func(o *statServerOpts) { o.tlsBridgeCA = pem }
}

// WithPprof mounts Go's net/http/pprof handlers under /debug/pprof/. Off unless
// asked for: the profiles expose the process's internals — allocation stack
// traces, argv (cmdline), and a caller's ability to start CPU profiling and
// tracing — so the host enables it only where the stats port is loopback-only
// (cmd/cortex reads listener.bind_loopback_only, the same gate as the session
// API's clear). The handlers also refuse a non-loopback Host and any request
// carrying Origin, the erase guards' browser defenses — pprofx.RegisterPprof's,
// the one guarded pprof surface shared with the agentop viewer.
//
// Side effect of the import: net/http/pprof's init registers /debug/pprof/* on
// http.DefaultServeMux in every binary linking pprofx. Nothing in this tree
// serves that mux — an http.Server built with a nil Handler would, and would
// expose these ungated, so none may be.
func WithPprof(enabled bool) Option {
	return func(o *statServerOpts) { o.pprof = enabled }
}

// WithLoopbackOnly answers 403 on every route to a non-loopback Host or a request
// carrying Origin (httpx.LoopbackOnly). /config can hold a secret under a key name
// redact does not know, so a page doing DNS rebinding must not read it. The host
// enables it where the stats port is loopback-only (listener.bind_loopback_only).
func WithLoopbackOnly(enabled bool) Option {
	return func(o *statServerOpts) { o.loopbackOnly = enabled }
}

// WithExtraStats adds one top-level key name to the /stats document, with fn's map as its
// value, read per request. Without it the document is the merged plugin stats alone.
func WithExtraStats(name string, fn func() map[string]uint64) Option {
	return func(o *statServerOpts) { o.extraName, o.extraStats = name, fn }
}

// NewStatServer builds the stat HTTP server. configProvider is
// invoked per /config request and statsProvider per /stats request,
// so both reflect current state rather than a snapshot captured at
// construction.
func NewStatServer(addr string, configProvider ConfigProvider, statsProvider StatsProvider, opts ...Option) *StatServer {
	var o statServerOpts
	for _, opt := range opts {
		opt(&o)
	}

	mux := http.NewServeMux()

	mux.HandleFunc("/config", handleConfigFactory(configProvider))
	mux.HandleFunc("/stats", handleStatsFactory(statsProvider, o.extraName, o.extraStats))
	if o.reloadStatus != nil {
		mux.Handle("/reload/status", o.reloadStatus)
	}
	if o.pricingTable != nil {
		mux.Handle("/pricing/table", o.pricingTable)
	}
	if o.tlsBridgeUnread != nil {
		mux.Handle("/tls-bridge/unread", o.tlsBridgeUnread)
	}
	if len(o.tlsBridgeCA) > 0 {
		ca := o.tlsBridgeCA
		mux.HandleFunc(TLSBridgeCAPath, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", "application/x-pem-file")
			_, _ = w.Write(ca)
		})
		fp := CAFingerprint(ca) + "\n"
		mux.HandleFunc(TLSBridgeCAFingerprintPath, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte(fp))
		})
	}
	if o.pprof {
		// /debug/pprof/block and /mutex stay empty without these: the handlers
		// exist, but the runtime records nothing unless asked. Both cost only
		// when the event they measure happens — a blocked goroutine or a contended
		// mutex — so they ride the same gate as the handlers rather than running
		// on deployments where pprof is off.
		runtime.SetBlockProfileRate(1)
		runtime.SetMutexProfileFraction(1)
		pprofx.RegisterPprof(mux)
	}

	indexPage := statServerIndex
	if o.pprof {
		indexPage = strings.Replace(statServerIndex, "{{pprof}}",
			`<li><a href="/debug/pprof/">Go pprof profiles</a></li>`, 1)
	} else {
		indexPage = strings.Replace(statServerIndex, "{{pprof}}", "", 1)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, indexPage)
	})

	var handler http.Handler = mux
	if o.loopbackOnly {
		handler = httpx.LoopbackOnly(mux)
	}
	return &StatServer{
		server: &http.Server{
			Addr:              addr,
			Handler:           handler,
			ReadHeaderTimeout: 10 * time.Second,
		},
	}
}

func handleConfigFactory(provider ConfigProvider) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		raw, err := json.Marshal(provider())
		if err != nil {
			slog.Default().Info("Failed to marshal configuration", "err", err)
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"marshal failed"}` + "\n"))
			return
		}
		redacted := redact.JSON(raw)
		redacted = append(redacted, '\n')
		if _, err := w.Write(redacted); err != nil {
			slog.Default().Info("Failed to send configuration", "err", err)
		}
	}
}

func handleStatsFactory(provider StatsProvider, extraName string, extra func() map[string]uint64) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Provider returns a freshly-merged *auth.Stats. Nil means
		// "no source plugins" — render an empty object rather than
		// failing, so the endpoint shape is stable even on pipelines
		// that register no stats sources.
		stats := provider()
		if stats == nil {
			stats = auth.NewStats()
		}
		var doc any = stats
		if extra != nil {
			m, err := statsWithExtra(stats, extraName, extra())
			if err != nil {
				slog.Default().Info("Failed to marshal stats", "err", err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			doc = m
		}
		err := json.NewEncoder(w).Encode(doc)
		if err != nil {
			slog.Default().Info("Failed to send stats", "err", err)
		}
	}
}

// statsWithExtra is the stats document with one more top-level key.
// RawMessage values keep the base document's numbers as written.
func statsWithExtra(stats *auth.Stats, name string, extra map[string]uint64) (map[string]json.RawMessage, error) {
	raw, err := json.Marshal(stats)
	if err != nil {
		return nil, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if m[name], err = json.Marshal(extra); err != nil {
		return nil, err
	}
	return m, nil
}

// Serve serves on an already-bound listener, letting the caller bind first (and
// handle a bind error synchronously) before the server starts accepting.
func (s *StatServer) Serve(l net.Listener) error {
	return s.server.Serve(l)
}

func (s *StatServer) Shutdown(ctx context.Context) error {
	return s.server.Shutdown(ctx)
}

// Close stops the server at once: the listener closes and any request in flight is
// dropped. For a stop that frees the port immediately; Shutdown is the draining one.
func (s *StatServer) Close() error {
	return s.server.Close()
}

// statServerIndex is the / body, with {{pprof}} a slot WithPprof fills.
const statServerIndex = `<!DOCTYPE html>
<html>
  <body>
    <ul>
    <li><a href="/config">Rossoctl AuthBridge configuration</a></li>
    <li><a href="/stats">Rossoctl AuthBridge statistics</a></li>
    <li><a href="/reload/status">Config reload status</a></li>
    <li><a href="/pricing/table">Pricing table</a> (add <code>?host=&lt;gateway&gt;</code> for the rates that endpoint is actually charged)</li>
    <li><a href="/tls-bridge/unread">Programs the TLS bridge is not reading</a></li>
    <li><a href="/tls-bridge/ca.crt">The TLS bridge's CA certificate</a></li>
    {{pprof}}
    </ul>
  </body>
</html>`
