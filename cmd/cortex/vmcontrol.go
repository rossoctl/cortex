//go:build include_driver_moca

package main

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/rossoctl/cortex/cmd/agentop/cli"
	"github.com/rossoctl/cortex/core/listener/egressallow"
	"github.com/rossoctl/cortex/core/listener/egressguard"
	"github.com/rossoctl/cortex/core/listener/forwardproxy"
	"github.com/rossoctl/cortex/core/listener/vmcontrol"
)

// The MOCA SBX VM control channel (#1477), configured env-only: the conformance
// harness drives it through MOCA_EGRESS_CONTROL_SOCK / _UIDS, and operator-facing
// YAML fields follow once there is an operator to configure them. Linked only
// into the hostegress build (include_driver_moca), and off there unless
// MOCA_EGRESS_CONTROL_SOCK names a path. vmcontrol_off.go stands in elsewhere.

const (
	envTenancy = "MOCA_TENANCY"
	// Taken from cli, not spelled again: cli.Main reads the same variable to decide
	// that a bare `cortex` on a moca host serves instead of opening the viewer, and two
	// copies of the literal can drift apart with nothing to catch it.
	envControlSock = cli.MocaControlSockEnv
	envControlUIDs = "MOCA_EGRESS_CONTROL_UIDS"
	// envEgressAllow is the MOCA egress contract's delivery channel: the
	// conformance harness arms the target's allow list by setting it, with no
	// config file involved. The name is that contract's, used verbatim.
	envEgressAllow = "MOCA_EGRESS_ALLOW"
	// The cap variables keep moca-egress's names, so one deployment
	// configures either proxy.
	envMaxConnsPerVM         = "MOCA_EGRESS_MAX_CONNS_PER_VM"
	envMaxRequestsPerSession = "MOCA_EGRESS_MAX_REQUESTS_PER_SESSION"

	envIdleTimeout       = "MOCA_EGRESS_IDLE_TIMEOUT_S"
	envRespHeaderTimeout = "MOCA_EGRESS_RESPONSE_HEADER_TIMEOUT_S"
	envResolver          = "MOCA_EGRESS_RESOLVER"
	envPermitCIDRs       = "MOCA_EGRESS_PERMIT_CIDRS"

	// Credentials (#2088): the URL turns them on; the other names are read
	// only with it, so one set alone is a start-up error (the need-URL list
	// below).
	envCredentialsURL       = "MOCA_EGRESS_CREDENTIALS_URL"
	envCredentialsTokenFile = "MOCA_EGRESS_CREDENTIALS_TOKEN_FILE"
	envCredentialsCA        = "MOCA_EGRESS_CREDENTIALS_CA"
	envCredentialsTimeout   = "MOCA_EGRESS_CREDENTIALS_TIMEOUT"
	envNoneTTL              = "MOCA_EGRESS_NONE_TTL_S"
	envCACertFile           = "MOCA_EGRESS_CA_CERT_FILE"
	envCAKeyFile            = "MOCA_EGRESS_CA_KEY_FILE"
	envUpstreamCA           = "MOCA_EGRESS_UPSTREAM_CA"
	// envCredDir is moca's service-directory variable: the credential files'
	// default location when the explicit variable is not set.
	envCredDir = "CREDENTIALS_DIRECTORY"
)

// moca's file defaults under CREDENTIALS_DIRECTORY.
const (
	credDirToken   = "egress-token"
	credDirAPICA   = "egress-api-ca.crt"
	credDirCACert  = "egress-ca.crt"
	credDirCAKey   = "egress-ca.key"
	defaultNoneTTL = 60 * time.Second
)

// credentialSettingsNeedURL are read only with MOCA_EGRESS_CREDENTIALS_URL;
// one set alone is a misconfiguration, not a silent no-op.
var credentialSettingsNeedURL = []string{
	envCredentialsTokenFile,
	envCredentialsCA,
	envCredentialsTimeout,
	envNoneTTL,
	envCACertFile,
	envCAKeyFile,
	envUpstreamCA,
}

// controlConfig is the resolved VM control channel; a zero Socket means off.
type controlConfig struct {
	Socket      string
	AllowedUIDs []int
	Limits      vmcontrol.Limits
	// Allow is MOCA_EGRESS_ALLOW parsed with moca's grammar; nil with
	// AllowAll set means "*" — no allowlist, only the guard's refusals.
	Allow    *vmcontrol.AllowList
	AllowAll bool
	// Resolver is the guard's DNS server, host:port; empty keeps the
	// default resolver.
	Resolver string
	// PermitCIDRs are added to the guard's permit list.
	PermitCIDRs           []string
	ResponseHeaderTimeout time.Duration
	// Creds is the credential control plane's settings (#2088); a zero URL
	// means credentials are off. MocaCACertFile/MocaCAKeyFile are moca's
	// leaf-minting CA (per-VM interception, #2088 T6); UpstreamCA is added to
	// the system roots for upstream checks. Parsed here, used by the driver.
	Creds          vmcontrol.CredentialSettings
	MocaCACertFile string
	MocaCAKeyFile  string
	UpstreamCA     string
}

// egressAllower is the forward proxy's egress allow list: the config field
// when it names entries (strict grammar, wins), else the parsed
// MOCA_EGRESS_ALLOW, else nothing. Allow-all sets no matcher at all: the
// guard's permit list carries it instead. The int is the entry count for the
// start-up log.
func egressAllower(configured []string, cc controlConfig) (egressallow.Allower, int, error) {
	if len(configured) > 0 {
		m, err := egressallow.New(configured)
		if err != nil {
			return nil, 0, err
		}
		return m, len(configured), nil
	}
	if cc.Allow != nil {
		return cc.Allow, cc.Allow.Len(), nil
	}
	return nil, 0, nil
}

// guardSettings is what the driver adds to the egress guard: the permit list
// and the options moca's settings ask for. Off or no socket gives nothing,
// so the guard stays as the config alone built it. allowListConfigured is
// listener.egress_allow_hosts naming entries: the config list wins over
// MOCA_EGRESS_ALLOW (egressAllower's rule), so a "*" then adds no wildcard
// permits — a configured name that resolves into private space stays refused.
func guardSettings(cc controlConfig, allowListConfigured bool) (permit []string, opts []egressguard.Option) {
	if cc.Socket == "" {
		return nil, nil
	}
	permit = cc.PermitCIDRs
	if cc.AllowAll && !allowListConfigured {
		// All of v4 and v6: the guard's never-permitted tier (link-local,
		// unspecified, multicast, the cloud metadata addresses, broadcast)
		// still wins over any permit, so this is moca's allow-all rule.
		permit = append(permit, "0.0.0.0/0", "::/0")
	}
	opts = []egressguard.Option{egressguard.WithDialTimeout(10 * time.Second)}
	if cc.Resolver != "" {
		dialer := &net.Dialer{}
		resolver := &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, network, cc.Resolver)
			},
		}
		opts = append(opts, egressguard.WithResolver(resolver))
	}
	return permit, opts
}

// forwardOptions is what the driver adds to the forward proxy: the response
// header timeout moca's setting asked for, on every build that started the
// channel.
func forwardOptions(cc controlConfig) []forwardproxy.Option {
	if cc.Socket == "" {
		return nil
	}
	return []forwardproxy.Option{forwardproxy.WithResponseHeaderTimeout(cc.ResponseHeaderTimeout)}
}

// checkGuard fails the boot when the driver has guard settings but the guard
// is off: without it, allow-all and the resolver would not apply.
func checkGuard(cc controlConfig, guardOn bool) error {
	if cc.Socket != "" && !guardOn {
		return fmt.Errorf("%s is set: listener.egress_guard.enabled must be true", envControlSock)
	}
	return nil
}

// vmControlServer is the subset of the control server main needs — closing on
// shutdown, which unregisters every VM and waits for their aborted audit lines.
// An interface so the non-unix stub can exist without the package.
type vmControlServer interface{ Close() error }

// checkVMControlStarted fails the boot when the channel is configured but
// nothing started it, because the forward proxy role is off.
func checkVMControlStarted(cc controlConfig, srv vmControlServer) {
	if cc.Socket != "" && srv == nil {
		fatalf("vm control: %s is set but the forward proxy role is not enabled", envControlSock)
	}
}

// resolveControlConfig reads the VM control channel's environment through
// getenv. Every error names its variable; an unset MOCA_EGRESS_CONTROL_SOCK
// turns the whole channel off without looking at anything else, so the
// tenancy check only fires where MOCA actually deployed this proxy.
func resolveControlConfig(getenv func(string) string) (controlConfig, error) {
	var cc controlConfig
	cc.Socket = strings.TrimSpace(getenv(envControlSock))
	if cc.Socket == "" {
		// Earlier releases read MOCA_EGRESS_ALLOW without the socket. Say so, or
		// the deny-by-default list turns off in silence.
		if strings.TrimSpace(getenv(envEgressAllow)) != "" {
			slog.Warn("vm control: " + envEgressAllow + " is set but " + envControlSock + " is not; ignoring it (set listener.egress_allow_hosts)")
		}
		return cc, nil // feature off
	}
	// Tenancy is decided once, here, not per request: a Register carrying a
	// grant is refused by the registry with the same answer (MI1 S2).
	switch t := getenv(envTenancy); t {
	case "", "single":
	case "multi":
		return cc, fmt.Errorf("%s=multi: single-tenant only (MI1 S2)", envTenancy)
	default:
		return cc, fmt.Errorf("%s=%q: want unset or \"single\" (MI1 S2)", envTenancy, t)
	}
	// No default uid list: a control socket that admits nobody is a
	// misconfiguration, and one that admits everybody would be worse.
	raw := strings.TrimSpace(getenv(envControlUIDs))
	if raw == "" {
		return cc, fmt.Errorf("%s is required when %s is set", envControlUIDs, envControlSock)
	}
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		uid, err := strconv.Atoi(item)
		if err != nil || uid < 0 {
			return cc, fmt.Errorf("%s: %q is not a non-negative integer", envControlUIDs, item)
		}
		cc.AllowedUIDs = append(cc.AllowedUIDs, uid)
	}
	// moca requires the allow list with the control socket; so does this driver.
	if list, allowAll, err := vmcontrol.ParseAllow(getenv(envEgressAllow)); err != nil {
		return cc, fmt.Errorf("%s: %v", envEgressAllow, err)
	} else if allowAll {
		cc.AllowAll = true
	} else {
		cc.Allow = list
	}
	var err error
	if cc.Limits.MaxConnsPerVM, err = positiveInt(getenv, envMaxConnsPerVM); err != nil {
		return cc, err
	}
	if cc.Limits.MaxRequestsPerSession, err = positiveInt(getenv, envMaxRequestsPerSession); err != nil {
		return cc, err
	}
	if cc.Limits.IdleTimeout, err = positiveSeconds(getenv, envIdleTimeout, vmcontrol.DefaultIdleTimeout); err != nil {
		return cc, err
	}
	if cc.ResponseHeaderTimeout, err = positiveSeconds(getenv, envRespHeaderTimeout, cc.Limits.IdleTimeout); err != nil {
		return cc, err
	}
	if r := strings.TrimSpace(getenv(envResolver)); r != "" {
		if _, port, serr := net.SplitHostPort(r); serr != nil || port == "" {
			return cc, fmt.Errorf("%s=%q: want host:port", envResolver, r)
		}
		cc.Resolver = r
	}
	if raw := getenv(envPermitCIDRs); strings.TrimSpace(raw) != "" {
		for _, item := range strings.Split(raw, ",") {
			if item = strings.TrimSpace(item); item == "" {
				continue
			}
			// The error names no value: the list can name an internal range.
			if _, perr := netip.ParsePrefix(item); perr != nil {
				return cc, fmt.Errorf("%s: an item is not a valid CIDR", envPermitCIDRs)
			}
			cc.PermitCIDRs = append(cc.PermitCIDRs, item)
		}
	}
	if strings.TrimSpace(getenv(envCredentialsURL)) == "" {
		for _, name := range credentialSettingsNeedURL {
			if strings.TrimSpace(getenv(name)) != "" {
				return cc, fmt.Errorf("%s is set but %s is not", name, envCredentialsURL)
			}
		}
		return cc, nil
	}
	if err := resolveCredentialSettings(getenv, &cc); err != nil {
		return cc, err
	}
	return cc, nil
}

// credFileDefault answers name's value: the explicit variable, else the
// file default under CREDENTIALS_DIRECTORY when that directory is set and
// the default file exists (moca's rule: a default nobody deployed must not
// turn into a boot failure).
func credFileDefault(getenv func(string) string, name, def string, mustExist bool) string {
	if v := strings.TrimSpace(getenv(name)); v != "" {
		return v
	}
	dir := getenv(envCredDir)
	if dir == "" {
		return ""
	}
	p := filepath.Join(dir, def)
	if mustExist {
		if _, err := os.Stat(p); err != nil {
			return ""
		}
	}
	return p
}

// resolveCredentialSettings reads the credential settings with the URL set:
// the file defaults under CREDENTIALS_DIRECTORY, the timeout (default 3 s)
// and the none TTL (default 60 s, clamped 5-300 s).
func resolveCredentialSettings(getenv func(string) string, cc *controlConfig) error {
	var err error
	cc.Creds = vmcontrol.CredentialSettings{
		URL:       strings.TrimSpace(getenv(envCredentialsURL)),
		TokenFile: credFileDefault(getenv, envCredentialsTokenFile, credDirToken, false),
		// The API CA replaces this client's roots; its file default counts
		// only when moca deployed it.
		CA: credFileDefault(getenv, envCredentialsCA, credDirAPICA, true),
	}
	if cc.Creds.Timeout, err = positiveSeconds(getenv, envCredentialsTimeout, vmcontrol.DefaultCredTimeout); err != nil {
		return err
	}
	if cc.Creds.NoneTTL, err = positiveSeconds(getenv, envNoneTTL, defaultNoneTTL); err != nil {
		return err
	}
	if cc.Creds.NoneTTL < 5*time.Second {
		cc.Creds.NoneTTL = 5 * time.Second
	}
	if cc.Creds.NoneTTL > 300*time.Second {
		cc.Creds.NoneTTL = 300 * time.Second
	}
	cc.MocaCACertFile = credFileDefault(getenv, envCACertFile, credDirCACert, false)
	cc.MocaCAKeyFile = credFileDefault(getenv, envCAKeyFile, credDirCAKey, false)
	cc.UpstreamCA = strings.TrimSpace(getenv(envUpstreamCA))
	// The leaf CA reaches the driver through the settings; SetCredentials
	// fails the boot when the URL is set but the pair is missing or unusable.
	cc.Creds.LeafCACertFile = cc.MocaCACertFile
	cc.Creds.LeafCAKeyFile = cc.MocaCAKeyFile
	cc.Creds.UpstreamCAFile = cc.UpstreamCA
	return nil
}

// resolveEgressAllow picks whether MOCA_EGRESS_ALLOW is present at all, for
// the built-in config's required-setting check: the variable is the MOCA
// egress contract's delivery channel and must be set with the socket.
func resolveEgressAllow(configured []string, getenv func(string) string) []string {
	if len(configured) > 0 {
		return configured
	}
	raw := strings.TrimSpace(getenv(envEgressAllow))
	if raw == "" {
		return nil
	}
	var entries []string
	for _, e := range strings.Split(raw, ",") {
		if e = strings.TrimSpace(e); e != "" {
			entries = append(entries, e)
		}
	}
	return entries
}

// positiveInt reads name as a positive integer; unset is 0.
func positiveInt(getenv func(string) string, name string) (int, error) {
	raw := strings.TrimSpace(getenv(name))
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s=%q: want a positive integer", name, raw)
	}
	return n, nil
}

// positiveSeconds reads name as a positive integer of seconds; unset is def.
// maxSeconds is the ceiling time.Duration can hold, so the multiply below
// cannot wrap to a negative.
const maxSeconds = math.MaxInt64 / int64(time.Second)

func positiveSeconds(getenv func(string) string, name string, def time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(getenv(name))
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 || int64(n) > maxSeconds {
		return 0, fmt.Errorf("%s=%q: want a positive integer of seconds", name, raw)
	}
	return time.Duration(n) * time.Second, nil
}
