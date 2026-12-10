package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/portable"
)

// localProbeTimeout bounds the "is a local Cortex actually up?" check. It runs
// before the TUI starts, on the happy path of every bare `agentop`, so it has to be
// short enough not to feel like a hang.
const localProbeTimeout = 400 * time.Millisecond

// localStartupWait bounds the session API's answer once a connection to it has been
// made — the one case the probe waits on. A proxy binds every port before it opens
// its session archive and serves only once that is done, seconds later on a loaded
// machine; meanwhile the kernel accepts connections to the bound socket. So connected-but-silent is a Cortex that is starting, and answering 400ms
// of it with the cluster picker is what agentop did on every launch that met a
// restart. Nothing listening is still refused at the connect, inside
// localProbeTimeout. A var so a test of a socket that never answers need not wait it out.
var localStartupWait = 6 * time.Second

// localStartingNotice is how long waitForLocalSessionAPI waits for an answer before
// it says the Cortex is starting: past the dial's own bound, so a probe still
// waiting is a connected one. A var so a test can set when the notice shows.
var localStartingNotice = localProbeTimeout + 100*time.Millisecond

// localSessionEndpoint returns the session API URL of the Cortex installed on
// this machine, or "" if there isn't one.
//
// Read from the config rather than hardcoded so it follows a port the operator
// changed. The in-cluster default is 9094 and a local install uses 47601, which
// is exactly the kind of difference a constant gets wrong.
func localSessionEndpoint() string {
	cfg, _, err := localCortexConfig()
	if err != nil {
		return ""
	}
	return dialURL(cfg.Listener.SessionAPIAddr)
}

// clientSessionEndpoint is the session API a client command (cost, report, export,
// norecord, pipeline, import) reads when it is given no --endpoint.
//
// In portable mode it is the instance Main resolved for the command before dispatching
// it (portableResolvePorts): this directory's, or the Cortex it borrowed and named. NEVER
// localSessionEndpoint there: that reads ~/.cortex/config.yaml, so it names an installed
// Cortex, and a portable user would read the install's sessions and spend while looking
// at a directory of their own (#2474). localCortexConfig itself is left alone because
// installedPorts needs exactly that file to find an install to borrow.
//
// "" in portable mode when Main resolved nothing, which it does only for a command that
// named its endpoint or asked for help, so a caller never falls back to the install.
func clientSessionEndpoint() string {
	if portableReq.On {
		return portableClientSessionAPI()
	}
	return localSessionEndpoint()
}

// clientEndpointUsage is --endpoint's help for a client command: which Cortex it reads when
// --endpoint is not given. Unchanged with portable mode off (clawgenti on #2475).
func clientEndpointUsage() string {
	if portableReq.On {
		return "session API URL of the proxy (default: this directory's portable Cortex, or the one it finds running)"
	}
	return "session API URL of the proxy (default: the Cortex installed on this machine)"
}

// configFlagUsage is --config's help for server and script: which config they change when
// --config is not given. Unchanged with portable mode off (clawgenti on #2478).
func configFlagUsage() string {
	if portableReq.On {
		return "Cortex config file (default this directory's ./" + portable.DirName + "/config.yaml)"
	}
	return "Cortex config file (default ~/.cortex/config.yaml)"
}

// clientConfigProblem is localConfigProblem for a client command: "" in portable mode,
// where ~/.cortex/config.yaml is not what the command reads, so a broken one there is not
// the reason it found no Cortex.
func clientConfigProblem() string {
	if portableReq.On {
		return ""
	}
	return localConfigProblem()
}

// localCortexConfig loads ~/.cortex/config.yaml and returns it with the path it
// came from. The path is what the editor needs: it is the file the local proxy
// was started with and is watching, so writing it is how a local pipeline edit
// takes effect.
func localCortexConfig() (*config.Config, string, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil, "", fmt.Errorf("no home directory")
	}
	path := filepath.Join(home, ".cortex", "config.yaml")
	cfg, err := config.Load(path)
	if err != nil {
		return nil, "", err
	}
	return cfg, path, nil
}

// localConfigProblem is why ~/.cortex/config.yaml names no local Cortex when the file
// is there but will not load, and "" when it loads or is not there. The commands that
// fall back to the local Cortex say this rather than that none is configured: a proxy
// that was running rejected the same edit and is still serving the config it loaded
// before (#1282).
func localConfigProblem() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	_, err = config.Load(filepath.Join(home, ".cortex", "config.yaml"))
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	return "~/.cortex/config.yaml will not load: " + err.Error()
}

// localEditTargets returns the config file a local pipeline edit writes and the
// base URL whose /reload/status confirms the proxy picked it up. Both empty when
// this machine has no usable local Cortex config, or when nothing answers where
// the config says the stats server is.
//
// The address has to be bootstrapped from the file — asking the running proxy
// where it serves /reload/status would require already knowing that address —
// but the value is then PROVEN by probing it, for a reason worth spelling out.
// config.Load defaults an absent stats.address to ":9093" (an in-cluster
// default), while a local install serves 47602. So a hand-written or
// pre-pinning config with no stats: block yields http://localhost:9093, where
// nothing is listening. That is not a harmless wrong guess: the poll would take
// 5 transport errors to a PollFailure, and RollbackCmd would then REVERT an
// edit that had already applied and hot-reloaded correctly, while reporting "is
// the local proxy still running?" about a perfectly healthy proxy.
//
// Returning empty instead means `e` declines with a message about there being
// no local target, which is a far better outcome than undoing the operator's
// work and blaming the proxy. Mirrors localSessionAPIUp, which probes for the
// same class of reason.
func localEditTargets() (configPath, statsURL string) {
	cfg, path, err := localCortexConfig()
	if err != nil {
		return "", ""
	}
	statsURL = dialURL(cfg.Stats.StatsAddress)
	if statsURL == "" || !localStatsUp(statsURL) {
		return "", ""
	}
	return path, statsURL
}

// localStatsUp reports whether a reload-status endpoint is answering at base.
//
// Probes /reload/status specifically, not just the port: that is the endpoint
// the edit flow depends on, and it is absent unless the stats server was built
// WithReloadStatus. A 200 from something else holding the port would be just as
// wrong as nothing at all.
func localStatsUp(base string) bool {
	c := &http.Client{Timeout: localProbeTimeout}
	resp, err := c.Get(base + "/reload/status") //nolint:noctx // bounded by Timeout
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false
	}
	// Decode it: the poll parses this same shape, so a body it cannot read is a
	// dead end however healthy the status code looked.
	var probe struct {
		ReloadsOK *int64 `json:"reloads_ok"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&probe); err != nil {
		return false
	}
	return probe.ReloadsOK != nil
}

// dialURL turns a bind address from the config into a URL a client can connect
// to, or "" if it names no port.
func dialURL(addr string) string {
	if addr == "" {
		return ""
	}
	// SplitHostPort rather than strings.Cut, which splits at the first colon and
	// mangles "[::1]:9094" into host="[" — producing a URL that simply fails to
	// connect, after which agentop falls silently through to the cluster picker.
	host, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		return ""
	}
	// A bind address is not a dial address: ":9094", "0.0.0.0:9094" and
	// "[::]:9094" all need a host a client can connect to.
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "localhost"
	}
	return "http://" + net.JoinHostPort(host, port)
}

// localSessionAPIUp reports whether something is listening and answering there.
//
// Checked before choosing it over the cluster picker: a stale ~/.cortex/config.yaml
// left by an install that is no longer running must not hijack `agentop` away from
// the picker for someone working against a cluster.
func localSessionAPIUp(endpoint string) bool {
	if endpoint == "" {
		return false
	}
	// Two bounds, one per question: the dial says whether anything is there, and the
	// client timeout how long something that is there may take to answer. See
	// localStartupWait.
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = (&net.Dialer{Timeout: localProbeTimeout}).DialContext
	defer tr.CloseIdleConnections()
	c := &http.Client{Timeout: localStartupWait, Transport: tr}
	resp, err := c.Get(endpoint + "/v1/sessions") //nolint:noctx // bounded by Timeout
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	// Only 2xx. The session API answers GET /v1/sessions with 200, so anything
	// else — a 404 from an unrelated service that happens to hold the port — is
	// not ours, and selecting it would send agentop somewhere useless instead of to
	// the cluster picker.
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

// waitForLocalSessionAPI is localSessionAPIUp with a word to w once the answer is slow
// enough to notice — which is a Cortex still starting, since nothing listening is
// answered at the connect. Written before the TUI takes the screen, so it is seen.
func waitForLocalSessionAPI(endpoint string, w io.Writer) bool {
	done := make(chan bool, 1)
	go func() { done <- localSessionAPIUp(endpoint) }()
	select {
	case up := <-done:
		return up
	// A dial that was going to fail has failed by localStartingNotice, and must not
	// be called "starting".
	case <-time.After(localStartingNotice):
		fmt.Fprintf(w, "cortex: the Cortex at %s is starting; waiting for it…\n", endpoint)
		return <-done
	}
}

// dialable is a cheap pre-check used only to keep the error message useful when
// the config exists but nothing is running.
func dialable(endpoint string) bool {
	hostport := strings.TrimPrefix(strings.TrimPrefix(endpoint, "http://"), "https://")
	conn, err := net.DialTimeout("tcp", hostport, localProbeTimeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// runningConfigTimeout bounds the fetch of a running proxy's live config. Longer
// than localProbeTimeout because this one is not a speculative "is anything
// there?" on a hot path — the user has explicitly asked to run something through
// the proxy, so a slow answer beats a wrong one.
const runningConfigTimeout = 2 * time.Second

// defaultCortexStatsURL is where a local Cortex serves its stats endpoints.
//
// A fixed default rather than a value read from ~/.cortex/config.yaml. The file
// would only ever tell us where to ask, and reading it for that reintroduces the
// staleness the live fetch exists to avoid: an edited stats address would send
// agentop to the wrong port and have it report "nothing running" about a proxy that
// is running fine. One well-known port, with --cortex-stats-url for a non-default
// install.
const defaultCortexStatsURL = "http://localhost:47602/"

// errNoRunningCortex means nothing answered at the stats URL.
var errNoRunningCortex = errors.New("no Cortex is running on this machine")

// runningConfigFields holds the only /config fields that agentop exec and
// praxisRefusal read.
// A decode into the full config.Config fails when a newer proxy changes the type
// of any field. This struct ignores the fields it does not hold.
type runningConfigFields struct {
	Listener struct {
		ForwardProxyAddr string `json:"forward_proxy_addr"`
		SessionAPIAddr   string `json:"session_api_addr"`
	} `json:"listener"`
	// A pointer, so that a /config without tls_bridge gives a nil TLSBridge.
	TLSBridge *struct {
		Mode  string `json:"mode"`
		CADir string `json:"ca_dir"`
	} `json:"tls_bridge"`
	Praxis *struct {
		Enabled bool `json:"enabled"`
	} `json:"praxis"`
}

// runningConfig returns the config of the Cortex actually running, fetched from
// the stats server's /config endpoint under base. Only the fields in
// runningConfigFields are set. All other fields have their zero values.
//
// Read from the running process rather than from ~/.cortex/config.yaml on purpose.
// `agentop exec` hands its child the addresses of a proxy that must be up for the
// child to work at all, so the file is the wrong source of truth twice over: it can
// have been edited since the proxy started (listener addresses are not hot-reloaded
// at all), and it says nothing about whether anything is listening. Asking the
// process means the values describe the thing that will actually serve the request,
// and a proxy that is down is reported as down rather than yielding an environment
// that points at nothing.
// TRUST NOTE, considered rather than missed: this moves the trust anchor from a
// file only the user can write to whatever answers on a TCP port. The response
// carries tls_bridge.ca_dir, from which exec derives a CA path it injects into four
// variables that REPLACE the child's trust store — so anything able to bind 47602
// before Cortex does (no privileges needed, any local account) could hand back a
// proxy URL and a CA of its choosing. `claude-code enable` reads a file instead, so
// this is new surface rather than a regression.
//
// Not hardened further here: on a single-user workstation a local process that can
// squat a port can generally also write ~/.cortex, so the file path is not much
// stronger, and requiring the response to "look like Cortex" is a speed bump rather
// than a boundary. Worth revisiting if agentop ever runs somewhere multi-tenant —
// checking that ca_dir is where agentop expects Cortex's own to be would be the
// cheapest first step.
func runningConfig(base string) (*config.Config, error) {
	return runningConfigWithin(base, runningConfigTimeout)
}

// runningConfigWithin is runningConfig with its own bound, for a probe that must not
// hang a command's start.
func runningConfigWithin(base string, timeout time.Duration) (*config.Config, error) {
	u, perr := url.Parse(base)
	if perr != nil || u.Host == "" {
		return nil, fmt.Errorf("%q is not a URL like %s", base, defaultCortexStatsURL)
	}
	// JoinPath rather than concatenation, so a base with or without a trailing
	// slash — and the documented default has one — yields exactly one "/config".
	cfgURL := u.JoinPath("config").String()

	c := &http.Client{Timeout: timeout}
	resp, err := c.Get(cfgURL) //nolint:noctx // bounded by Timeout
	if err != nil {
		return nil, fmt.Errorf("%w (nothing answered at %s)", errNoRunningCortex, cfgURL)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%w (%s returned %s)", errNoRunningCortex, cfgURL, resp.Status)
	}

	// Capped read: a local endpoint, but a wrong service holding the port should not
	// stream unbounded JSON into agentop.
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", cfgURL, err)
	}
	var got runningConfigFields
	if uerr := json.Unmarshal(body, &got); uerr != nil {
		return nil, fmt.Errorf("%s did not return a Cortex config: %w", cfgURL, uerr)
	}
	cfg := config.Config{Listener: config.ListenerConfig{
		ForwardProxyAddr: got.Listener.ForwardProxyAddr,
		SessionAPIAddr:   got.Listener.SessionAPIAddr,
	}}
	if got.TLSBridge != nil {
		cfg.TLSBridge = &config.TLSBridgeConfig{Mode: got.TLSBridge.Mode, CADir: got.TLSBridge.CADir}
	}
	if got.Praxis != nil && got.Praxis.Enabled {
		cfg.Praxis = &config.PraxisConfig{Enabled: true}
	}
	// /config redacts values whose keys end in secret/password/token/key/
	// credential (and the "mappings" host→credential block), exempting the
	// non-secret token forms: *_tokens counts and *_per_token rates.
	// Nothing exec reads is redacted — forward_proxy_addr, tls_bridge.mode and
	// tls_bridge.ca_dir all survive — but an empty proxy address would otherwise
	// surface as a confusing downstream error, so it is named here.
	if cfg.Listener.ForwardProxyAddr == "" {
		return nil, fmt.Errorf("the Cortex at %s reports no listener.forward_proxy_addr", cfgURL)
	}
	return &cfg, nil
}
