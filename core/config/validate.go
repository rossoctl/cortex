package config

import (
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/net/http/httpguts"

	"github.com/rossoctl/cortex/core/cost/pricing"
	"github.com/rossoctl/cortex/core/pipeline"
)

// Validate checks the top-level runtime config: mode and listener combo.
// Plugin-specific validation (issuer, token URL, identity type,
// jwt_audience) lives inside each plugin's Configure and runs at
// pipeline build time.
//
// Empty pipelines are permitted: AuthBridge will run as a pass-through
// on any stage with no plugins. This supports testing scenarios and
// asymmetric deployments (e.g. inbound auth only, no outbound token
// exchange). Operators get a startup WARN per empty stage from
// WarnEmptyPipelines so the open-proxy condition is visible in logs.
func Validate(cfg *Config) error {
	switch cfg.Mode {
	case ModeEnvoySidecar, ModeProxySidecar:
		// valid
	case "":
		return fmt.Errorf("mode is required (envoy-sidecar or proxy-sidecar)")
	default:
		return fmt.Errorf("unknown mode %q (valid: envoy-sidecar, proxy-sidecar)", cfg.Mode)
	}
	if err := validateListeners(cfg); err != nil {
		return err
	}
	if err := validateSession(cfg); err != nil {
		return err
	}
	if err := validateCostLedger(cfg); err != nil {
		return err
	}
	if err := validateSessionArchive(cfg); err != nil {
		return err
	}
	if err := validatePraxis(cfg); err != nil {
		return err
	}
	if _, _, err := cfg.Update.Times(); err != nil {
		return err
	}
	if err := cfg.Accounting.Validate(); err != nil {
		return err
	}
	// The block as written: a bad metrics_push block fails config.Load, like every block. The
	// METRICS_PUSH_* overrides are runtime and are checked again at boot by push.Start, where a
	// bad METRICS_PUSH_URL only WARNs and turns the push off (MetricsPushConfig.Validate).
	if cfg.MetricsPush != nil {
		if err := cfg.MetricsPush.Validate(); err != nil {
			return err
		}
	}
	// The events block as written, the same as metrics_push: the EVENTS_* overrides and the hash
	// key file are checked again at boot by eventsexport.Start, where a bad value only WARNs and
	// turns the export off (EventsConfig.Validate).
	if cfg.Events != nil {
		if err := cfg.Events.Validate(); err != nil {
			return err
		}
	}
	return validatePricing(cfg)
}

// validateCostLedger refuses `cost_ledger.enabled: true` alongside
// `session.enabled: false`.
//
// The ledger is not an independent subsystem: it records by being added to the
// session store as a Recorder (sessions.AddRecorder(costLedger)), so with the store
// absent there is no path by which an event can reach it. The whole ledger block in
// cortex's main is nested inside `if cfg.Session.SessionEnabled()`, which
// meant this pair produced no error, no warning, and no log line naming the ledger at
// all — the operator who turned it on got silence, and the only way to find out was
// to read main.go.
//
// REFUSED rather than warned, because the combination cannot be made to work by any
// deployment decision: it is not "on but degraded", it is two settings that
// contradict each other. It is also refused on the EXPLICIT true only. An absent
// `enabled` means "the caller's default", which is on for a local install and off in
// Kubernetes (see CostLedgerConfig) — a deployment that legitimately wants sessions
// off has not asked for a ledger there, and failing its startup over a default it
// never wrote would be the wrong trade. That case gets a Warn at the call site that
// knows which default applies, since only the binary knows.
func validateCostLedger(cfg *Config) error {
	if cfg.CostLedger == nil || cfg.CostLedger.Enabled == nil || !*cfg.CostLedger.Enabled {
		return nil
	}
	if cfg.Session.SessionEnabled() {
		return nil
	}
	return fmt.Errorf("cost_ledger.enabled: true requires session tracking, but session.enabled is false: " +
		"the ledger records through the session store (it is registered as a Recorder on it), so with the " +
		"store off nothing can reach it and no cost history would be written — set session.enabled: true, " +
		"or drop cost_ledger.enabled")
}

// praxisOffSafe names the outbound plugins whose absence changes no allow or deny
// decision and no credential. In praxis mode cortex-gateway runs no outbound plugin
// (#1768), so validatePraxis refuses every other name unless its on_error is off.
// Add a plugin here when #1714 ports it to the gateway.
var praxisOffSafe = map[string]bool{
	"inference-parser":  true,
	"mcp-parser":        true,
	"a2a-parser":        true,
	"tool-prune":        true,
	"context-guru":      true,
	"lineage-telemetry": true,
}

// PraxisOffSafe returns the praxisOffSafe names, sorted.
func PraxisOffSafe() []string { return slices.Sorted(maps.Keys(praxisOffSafe)) }

// validatePraxis refuses praxis mode outside a loopback-only laptop install,
// beside mtls, and with an outbound plugin that is not in praxisOffSafe and not
// off. The ingest endpoint and the hop to cortex-gateway are loopback plaintext.
func validatePraxis(cfg *Config) error {
	if !cfg.PraxisEnabled() {
		return nil
	}
	if cfg.MTLS != nil {
		return fmt.Errorf("praxis.enabled: true cannot be used with mtls: drop the mtls block or praxis.enabled")
	}
	if !cfg.Listener.BindLoopbackOnly {
		return fmt.Errorf("praxis.enabled: true requires listener.bind_loopback_only: true")
	}
	// The rows reach Cortex only through POST /v1/ingest, which needs the session store.
	if !cfg.Session.SessionEnabled() {
		return fmt.Errorf("praxis.enabled: true cannot be used with session.enabled: false: Cortex ingests the gateway's rows into the session store")
	}
	for _, e := range cfg.Pipeline.Outbound.Plugins {
		// An off entry is never dispatched, so its absence cannot fail open.
		if !praxisOffSafe[e.Name] && e.OnError.Resolved() != pipeline.ErrorPolicyOff {
			return fmt.Errorf("praxis.enabled: true cannot be used with outbound plugin %q: cortex-gateway does not run it, so it would fail open; remove the plugin or praxis.enabled", e.Name)
		}
	}
	if err := validatePraxisPolicy(cfg.Praxis.Policy); err != nil {
		return err
	}
	if err := validatePraxisAddr("praxis.listen", cfg.Praxis.Listen); err != nil {
		return err
	}
	return validatePraxisAddr("praxis.egress", cfg.Praxis.Egress)
}

// validatePraxisPolicy refuses a policy block whose config_path is not an
// absolute path to an existing file. It does not parse the file: cortex-gateway does.
func validatePraxisPolicy(p *PraxisPolicyConfig) error {
	if p == nil {
		return nil
	}
	if p.ConfigPath == "" {
		return fmt.Errorf("praxis.policy.config_path: must be set when praxis.policy is set")
	}
	if !filepath.IsAbs(p.ConfigPath) {
		return fmt.Errorf("praxis.policy.config_path: %q must be an absolute path", p.ConfigPath)
	}
	fi, err := os.Stat(p.ConfigPath)
	if err != nil {
		return fmt.Errorf("praxis.policy.config_path: %w", err)
	}
	if fi.IsDir() {
		return fmt.Errorf("praxis.policy.config_path: %q is a directory, not a policy file", p.ConfigPath)
	}
	return nil
}

// validatePraxisAddr accepts an empty addr (the default applies) or a literal
// loopback host:port with a non-zero port.
func validatePraxisAddr(field, addr string) error {
	if addr == "" {
		return nil
	}
	ap, err := netip.ParseAddrPort(addr)
	if err != nil || !ap.Addr().IsLoopback() || ap.Port() == 0 {
		return fmt.Errorf("%s: %q must be a loopback IP and a non-zero port, such as %q", field, addr, "127.0.0.1:47605")
	}
	return nil
}

// validatePricing builds the rate table and discards it, so a fault in the
// `pricing:` section fails at startup beside every other config error.
//
// Building is the validation: the table's constructor is what rejects a malformed
// glob, both units set for one tier, a non-finite rate, or a row that prices
// nothing. Deferring to first use would surface those as silently unpriced traffic
// instead of an error, and unpriced traffic looks exactly like a deployment with no
// rates configured.
func validatePricing(cfg *Config) error {
	if _, err := pricing.Build(cfg.Pricing); err != nil {
		return err
	}
	return nil
}

func validateListeners(cfg *Config) error {
	switch cfg.Mode {
	case ModeEnvoySidecar:
		if cfg.Listener.ReverseProxyAddr != "" {
			return fmt.Errorf("envoy-sidecar mode does not support reverse_proxy_addr (use proxy-sidecar mode)")
		}
		if cfg.Listener.InboundInterception != "" {
			return fmt.Errorf("envoy-sidecar mode does not support inbound_interception (Envoy already intercepts inbound transparently)")
		}
	case ModeProxySidecar:
		if cfg.Listener.ExtProcAddr != "" {
			return fmt.Errorf("proxy-sidecar mode does not support ext_proc_addr (use envoy-sidecar mode)")
		}
		for _, r := range cfg.Listener.Roles {
			if r != RoleReverse && r != RoleForward {
				return fmt.Errorf("listener.roles: %q is not a valid role (use %q and/or %q)", r, RoleReverse, RoleForward)
			}
		}
		switch cfg.Listener.InboundInterception {
		case "", InboundInterceptionReverseProxy, InboundInterceptionTransparent:
			// valid
		default:
			return fmt.Errorf("listener.inbound_interception: %q is not valid (use %q or %q)",
				cfg.Listener.InboundInterception, InboundInterceptionReverseProxy, InboundInterceptionTransparent)
		}
		if v := cfg.Listener.DeclineResponsesWebSockets; v != nil {
			if cfg.Listener.ResponsesWebSockets != "" {
				return fmt.Errorf("listener.decline_responses_websockets and listener.responses_websockets are both set; " +
					"remove decline_responses_websockets, which responses_websockets replaced")
			}
			slog.Warn("listener.decline_responses_websockets is deprecated; use listener.responses_websockets",
				"decline_responses_websockets", *v, "responses_websockets", cfg.Listener.ResponsesWebSocketsMode())
		}
		switch cfg.Listener.ResponsesWebSockets {
		case "", ResponsesWebSocketsParse, ResponsesWebSocketsDecline, ResponsesWebSocketsForward:
			// valid
		default:
			return fmt.Errorf("listener.responses_websockets: %q is not valid (use %q, %q or %q)",
				cfg.Listener.ResponsesWebSockets, ResponsesWebSocketsParse, ResponsesWebSocketsDecline, ResponsesWebSocketsForward)
		}
		roles := cfg.Listener.ActiveRoles()
		if cfg.Listener.InboundTransparent() && !roles[RoleReverse] {
			return fmt.Errorf("listener.inbound_interception: transparent requires the %q role (it selects how inbound reaches the inbound pipeline)", RoleReverse)
		}
		// The reverse proxy forwards inbound traffic to reverse_proxy_backend,
		// so it's required only when the reverse role is active. A forward-only
		// deployment needs no backend, and transparent interception derives the
		// backend per connection from SO_ORIGINAL_DST rather than from config.
		if roles[RoleReverse] && !cfg.Listener.InboundTransparent() && cfg.Listener.ReverseProxyBackend == "" {
			return fmt.Errorf("proxy-sidecar mode with the reverse role requires listener.reverse_proxy_backend")
		}
		// The TLS bridge only rewrites outbound (forward-proxy) traffic; enabling
		// it without the forward role would be a silent no-op.
		if cfg.TLSBridge != nil && cfg.TLSBridge.Mode == "enabled" && !roles[RoleForward] {
			return fmt.Errorf("tls_bridge requires the forward role (it only affects outbound traffic)")
		}
	}
	return validateEgressFields(cfg)
}

// validateEgressFields checks the listener fields for an egress-proxy or a gateway ext_proc
// deployment. Every check passes when the fields are unset.
func validateEgressFields(cfg *Config) error {
	l := cfg.Listener
	if l.UpstreamProxy != "" {
		u, err := url.Parse(l.UpstreamProxy)
		if err != nil {
			return fmt.Errorf("listener.upstream_proxy: %w", err)
		}
		if u.Scheme != "http" {
			return fmt.Errorf("listener.upstream_proxy: %q must use the http scheme", l.UpstreamProxy)
		}
		if _, port, err := net.SplitHostPort(u.Host); err != nil || port == "" {
			return fmt.Errorf("listener.upstream_proxy: %q must name a host and a port", l.UpstreamProxy)
		}
		if u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return fmt.Errorf("listener.upstream_proxy: %q must be http://host:port, with no user, path, query or fragment", l.UpstreamProxy)
		}
		// The mTLS dialer would do a TLS handshake with the parent proxy.
		if cfg.MTLS != nil {
			return fmt.Errorf("listener.upstream_proxy cannot be used together with mtls")
		}
	}
	if h := l.ExtProcIdentityHeader; h != "" {
		if !httpguts.ValidHeaderFieldName(h) {
			return fmt.Errorf("listener.ext_proc_identity_header: %q is not a valid header name", h)
		}
		if strings.HasPrefix(strings.ToLower(h), "x-cortex-") {
			return fmt.Errorf("listener.ext_proc_identity_header: %q must not start with x-cortex-", h)
		}
		for _, id := range cfg.Session.IDHeaders {
			if strings.EqualFold(h, id) {
				return fmt.Errorf("listener.ext_proc_identity_header: %q is also in session.id_headers", h)
			}
		}
	}
	switch l.ExtProcBodyMode {
	case "", ExtProcBodyModeBuffered, ExtProcBodyModeFullDuplex:
	default:
		return fmt.Errorf("listener.ext_proc_body_mode: %q is not buffered or full_duplex", l.ExtProcBodyMode)
	}
	if l.ExtProcMaxBodyBytes < 0 {
		return fmt.Errorf("listener.ext_proc_max_body_bytes: %d must not be negative", l.ExtProcMaxBodyBytes)
	}
	if l.ExtProcMaxBodyBytes != 0 && l.ExtProcBodyMode != ExtProcBodyModeFullDuplex {
		return fmt.Errorf("listener.ext_proc_max_body_bytes: applies only with ext_proc_body_mode: full_duplex")
	}
	if l.ExtProcOutboundOnly && len(cfg.Pipeline.Inbound.Plugins) > 0 {
		return fmt.Errorf("listener.ext_proc_outbound_only: true never runs pipeline.inbound, " +
			"but pipeline.inbound has plugins: remove them, or drop listener.ext_proc_outbound_only")
	}
	return nil
}

// validateSession refuses a session.process_attribution other than auto, on and off. Read
// as auto, a typo would leave attribution on or off by accident.
// It also refuses a negative session.stamp_max_new_per_minute.
func validateSession(cfg *Config) error {
	switch cfg.Session.ProcessAttribution {
	case "", ProcessAttributionAuto, ProcessAttributionOn, ProcessAttributionOff:
	default:
		return fmt.Errorf("session.process_attribution must be auto, on or off, got %q", cfg.Session.ProcessAttribution)
	}
	if cfg.Session.StampMaxNewPerMinute < 0 {
		return fmt.Errorf("session.stamp_max_new_per_minute must be 0 (default 30) or more, got %d", cfg.Session.StampMaxNewPerMinute)
	}
	return nil
}

// validateSessionArchive refuses `session.archive.enabled: true` alongside `session.enabled:
// false`: the archive records through the session store, so with the store off it never sees an
// event. Only the explicit contradiction is refused — an unset archive with sessions off is a
// default nobody wrote, for the binary to warn about, as validateCostLedger reasons.
func validateSessionArchive(cfg *Config) error {
	a := cfg.Session.Archive
	if a == nil || a.Enabled == nil || !*a.Enabled || cfg.Session.SessionEnabled() {
		return nil
	}
	return fmt.Errorf("session.archive.enabled: true requires session tracking, but session.enabled is false: " +
		"the archive records through the session store, so with the store off nothing reaches it — " +
		"set session.enabled: true, or drop session.archive.enabled")
}
