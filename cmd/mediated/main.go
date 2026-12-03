// Command mediated is the reference host for core/mediate (#2288): it
// clothes the egress rewrite-and-decide function in a standalone HTTP
// process, so the function can be driven, measured and scaled without a
// listener, a config file or a deployment shape. It is a test vehicle,
// not a proxy — it forwards nothing; it answers with the Result.
//
// The API is one endpoint:
//
//	POST /v1/mediate  {"method","url","headers",{"caller":{...}}} → Result as JSON
//	GET  /healthz     → 200 when serving
//
// The caller is supplied in the request body. mediated performs no
// authentication and verifies no grant — the identity source is the
// deployment's seam (#2087's Binding, #2090's grants), deliberately out of
// scope here. Like the session API, mediated binds loopback by default
// and its answers carry real credential values: never expose it beyond
// the host that drives it.
//
// The state capabilities are the two the function defines, in their
// simplest homes: an in-memory MapResolver (seeded from --credential) or
// an always-miss resolver (--resolver-mode miss, the cold-cache
// benchmark), and an in-process per-session counter (--cap).
//
// Flags:
//
//	--addr host:port        listen address (default 127.0.0.1:47701)
//	--allow host:port       egress allowlist entry, repeatable; none means
//	                        the feature is off (every destination allowed)
//	--credential host=value register a credential for every caller at
//	                        host (Authorization: value), repeatable
//	--resolver-mode map|miss
//	--credentials-file path per-client credentials JSON,
//	                        {session: {host: value}} (map mode only)
//	--cap N                 per-session request cap; 0 disables
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/rossoctl/cortex/core/listener/egressallow"
	"github.com/rossoctl/cortex/core/listener/egressguard"
	"github.com/rossoctl/cortex/core/mediate"
)

// sharedSession is the one session every caller is mapped onto in the
// shared-credential (--credential) mode.
const sharedSession = "vehicle-shared"

// mediateRequest is the wire shape of POST /v1/mediate. Headers is a
// map of names to values (one value per name is enough for the policy
// plane; the data plane keeps its own request).
type mediateRequest struct {
	Method  string            `json:"method"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers,omitempty"`
	Caller  mediateCaller     `json:"caller"`
}

// mediateCaller carries the caller the driving harness asserts. mediated
// trusts it — see the package comment.
type mediateCaller struct {
	SessionID   string   `json:"session"`
	Subject     string   `json:"subject,omitempty"`
	Credentials []string `json:"credentials,omitempty"`
}

// mediateResponse is mediate.Result as JSON. set carries real credential
// values on a rewrite — the driving harness applies them and must not log
// them.
type mediateResponse struct {
	Action string             `json:"action"`
	Status int                `json:"status,omitempty"`
	Code   string             `json:"code,omitempty"`
	Reason string             `json:"reason,omitempty"`
	Set    map[string]string  `json:"set,omitempty"`
	Strip  []string           `json:"strip,omitempty"`
	Audit  mediate.AuditEvent `json:"audit"`
}

func main() {
	addr := flag.String("addr", "127.0.0.1:47701", "listen address")
	var allowList credentialFlags
	var credList credentialFlags
	flag.Var(&allowList, "allow", "egress allowlist entry host:port (repeatable)")
	flag.Var(&credList, "credential", "credential host=value for Authorization (repeatable)")
	resolverMode := flag.String("resolver-mode", "map", "resolver mode: map or miss")
	credentialsFile := flag.String("credentials-file", "", "per-client credentials JSON: {session: {host: value}} (map mode only)")
	cap := flag.Int("cap", 0, "per-session request cap (0 disables)")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, nil)).With("binary", "mediated")

	// The vehicle answers carry real credential values and there is no
	// authentication: it serves its driver and nothing else. Refuse the
	// command lines that would quietly measure the wrong mode, and the
	// addresses a driver could not reach.
	if err := validateModes(*credentialsFile, credList, *resolverMode); err != nil {
		log.Error("refusing contradictory flags", "err", err)
		os.Exit(1)
	}
	if err := requireLoopback(*addr); err != nil {
		log.Error("refusing non-loopback listen address", "addr", *addr, "err", err)
		os.Exit(1)
	}

	if len(allowList) == 0 {
		log.Warn("no --allow entries: the egress allowlist is OFF and every destination is allowed")
	}

	var allow *egressallow.Matcher
	if len(allowList) > 0 {
		m, err := egressallow.New(allowList)
		if err != nil {
			log.Error("allowlist entry refused", "err", err)
			os.Exit(1)
		}
		allow = m
	}
	guard, err := egressguard.New(nil)
	if err != nil {
		log.Error("egress guard", "err", err)
		os.Exit(1)
	}

	var resolver mediate.Resolver
	switch *resolverMode {
	case "map":
		if *credentialsFile != "" {
			// Per-client mode: each session's requests resolve to that
			// session's own secret — the (caller, host) keying the core
			// prescribes, with real map breadth. A request from client A
			// carrying A's placeholder must never resolve to B's secret.
			m, err := loadCredentialsFile(*credentialsFile)
			if err != nil {
				log.Error("credentials file", "err", err)
				os.Exit(1)
			}
			resolver = m
			log.Info("per-client credentials loaded", "path", *credentialsFile, "sessions", m.Len())
			break
		}
		// One credential shared by every caller: the throughput mode.
		// The resolver seam stays (caller, host)-keyed in core; the
		// sharing is this host's choice, made by mapping every caller
		// onto one session before the MapResolver sees it.
		m := mediate.NewMapResolver()
		for i, entry := range credList {
			host, value, ok := strings.Cut(entry, "=")
			if !ok {
				// The rejected argument may hold the secret itself, so
				// the error names only the position and the format.
				log.Error("--credential wants host=value", "arg", i)
				os.Exit(1)
			}
			m.Add(sharedSession, host, mediate.Credential{
				Name:    "vehicle",
				Headers: []mediate.HeaderRule{{Name: "Authorization", Value: value}},
			})
		}
		resolver = sharedCallersResolver{m}
	case "miss":
		resolver = mediate.MissResolver{}
	default:
		log.Error("unknown --resolver-mode", "mode", *resolverMode)
		os.Exit(1)
	}

	policy := mediate.Policy{Allow: allow, Guard: guard}
	deps := mediate.Deps{Resolver: resolver, Limiter: &mediate.SessionLimiter{Cap: *cap}}
	mux := newHandler(policy, deps, log)

	srv := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		// ReadTimeout bounds the body read too: a client that sends
		// complete headers and an unfinished JSON body cannot hold the
		// handler goroutine open past this.
		ReadTimeout: 30 * time.Second,
	}
	go func() {
		log.Info("mediated listening", "addr", *addr, "resolver", *resolverMode, "cap", *cap)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Error("serve", "err", err)
			os.Exit(1)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Error("shutdown", "err", err)
	}
	log.Info("stopped")
}

// newHandler builds mediated's HTTP surface: the health probe and the
// one mediation endpoint. It is a function, not main's body, so the tests
// drive the real handler without exec'ing the binary.
func newHandler(policy mediate.Policy, deps mediate.Deps, log *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /v1/mediate", func(w http.ResponseWriter, r *http.Request) {
		// A simple cross-origin form post carries form content types,
		// not application/json; refusing them keeps a local browser off
		// the endpoint.
		mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mt != "application/json" {
			http.Error(w, "content-type must be application/json", http.StatusUnsupportedMediaType)
			return
		}
		var req mediateRequest
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
		if err := dec.Decode(&req); err != nil {
			http.Error(w, "bad request body: "+err.Error(), http.StatusBadRequest)
			return
		}
		u, err := parseRequestURL(req.URL)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		h := http.Header{}
		for name, value := range req.Headers {
			h.Set(name, value)
		}
		caller := mediate.Caller{
			SessionID:   req.Caller.SessionID,
			Subject:     req.Caller.Subject,
			Credentials: req.Caller.Credentials,
		}
		res := mediate.Mediate(r.Context(), req.Method, u, h, caller, policy, deps)

		resp := mediateResponse{
			Action: actionName(res.Action),
			Status: res.Status,
			Code:   res.Code,
			Reason: res.Reason,
			Strip:  res.Strip,
			Audit:  res.Audit,
		}
		if res.Set != nil {
			resp.Set = make(map[string]string, len(res.Set))
			for name, values := range res.Set {
				if len(values) > 0 {
					resp.Set[name] = values[0]
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(resp); err != nil {
			log.Error("encode response", "err", err)
		}
	})
	return mux
}

// validateModes refuses the flag combinations that would silently
// measure the wrong mode: --credentials-file excludes --credential and
// needs map mode, and --credential needs map mode too — under miss a
// seeded credential is dropped without a word.
func validateModes(credentialsFile string, credList []string, mode string) error {
	if credentialsFile != "" && (len(credList) > 0 || mode != "map") {
		return fmt.Errorf("--credentials-file excludes --credential and needs --resolver-mode map")
	}
	if len(credList) > 0 && mode != "map" {
		return fmt.Errorf("--credential needs --resolver-mode map")
	}
	return nil
}

// requireLoopback answers whether addr binds loopback only. The vehicle
// has no authentication and its answers carry real credential values.
func requireLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if host == "" {
		return fmt.Errorf("no host in %q", addr)
	}
	if h := strings.TrimSuffix(host, "."); h == "localhost" {
		return nil
	}
	ip, err := netip.ParseAddr(strings.TrimSuffix(host, "."))
	if err != nil || !ip.IsLoopback() {
		return fmt.Errorf("%q is not a loopback address", host)
	}
	return nil
}

// loadCredentialsFile reads the per-client credentials JSON:
//
//	{"sbx-000001": {"api.example.com": "Bearer s-000001"}, ...}
//
// Each session gets its own Authorization value for each host it may
// reach: the (caller, host) keying the core prescribes, with the breadth
// a many-client deployment really has.
func loadCredentialsFile(path string) (*mediate.MapResolver, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var perClient map[string]map[string]string
	if err := json.Unmarshal(b, &perClient); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	m := mediate.NewMapResolver()
	for session, hosts := range perClient {
		for host, value := range hosts {
			m.Add(session, host, mediate.Credential{
				Name:    "per-client",
				Headers: []mediate.HeaderRule{{Name: "Authorization", Value: value}},
			})
		}
	}
	return m, nil
}

// parseRequestURL parses and sanity-checks the request's URL. The policy
// plane needs an absolute URL; a data-plane host forwarding a proxy-form
// request would reconstruct one first.
func parseRequestURL(raw string) (*url.URL, error) {
	if raw == "" {
		return nil, fmt.Errorf("url is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("url: %w", err)
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("url must be absolute, got %q", raw)
	}
	return u, nil
}

func actionName(a mediate.Action) string {
	switch a {
	case mediate.Pass:
		return "pass"
	case mediate.Rewrite:
		return "rewrite"
	default:
		return "refuse"
	}
}

// credentialFlags collects a repeatable string flag.
type credentialFlags []string

func (f *credentialFlags) String() string { return strings.Join(*f, ",") }
func (f *credentialFlags) Set(v string) error {
	*f = append(*f, v)
	return nil
}

// sharedCallersResolver answers for every caller from one session's
// entries — the vehicle's shared-credential mode. Per-caller keying stays
// the core's rule; a harness that wants to measure cross-tenant isolation
// runs its own resolver.
type sharedCallersResolver struct{ m *mediate.MapResolver }

func (s sharedCallersResolver) ResolveCredential(ctx context.Context, c mediate.Caller, host string) (mediate.Credential, bool) {
	return s.m.ResolveCredential(ctx, mediate.Caller{SessionID: sharedSession}, host)
}
