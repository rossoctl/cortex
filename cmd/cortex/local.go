package main

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/rossoctl/cortex/core/clientstate"
	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/tlsbridge"
)

// Everything Cortex writes for a user lives under ~/.cortex, so a laptop ends up
// with exactly one directory holding config, CA and keys rather than a CA
// scattered into whichever directory each command happened to run from.
const (
	cortexDirName = ".cortex"
	// localConfigName is the one config a local install has. There is deliberately
	// no second "cost-optimised" config: this one already carries both the parsers
	// and context-guru, and writeBuiltinConfig preserves edits, so filling in
	// context-guru's toolfilter remove list is all the difference ever amounted to. Two configs
	// meant two CAs, two sets of paths, and two pages of instructions that read
	// identically.
	localConfigName = "config.yaml"
	// caDirName holds the bridge CA. Separate from the config so one directory
	// listing distinguishes "your settings" from "generated key material".
	caDirName = "ca"
	// localDirFallback is the directory --local used before the CA moved under
	// $HOME. It is no longer written to; it survives so main.go can spot a stale
	// one left in a working directory and warn that the client's trust anchor
	// needs updating.
	localDirFallback = "cortex-ca"
)

// defaultCortexDir returns ~/.cortex, or an error if there is no resolvable home
// directory.
//
// This used to be cwd-relative unconditionally, on the reasoning that no
// absolute path should be baked into the binary. Resolving $HOME at runtime
// satisfies that while keeping the private key in one predictable place — and
// the cwd default had a real cost: it dropped a CA and private key into
// whatever directory the proxy was started from, including checkouts.
//
// It returns an error rather than falling back to a relative path, because that
// fallback silently reintroduced exactly that bug: no $HOME meant the key landed
// in the working directory again, with nothing said about it. UserHomeDir only
// fails when $HOME is unset — a bare `env -i`, some systemd units, a scratch
// container — so failing loudly costs nothing anyone hits by accident, and
// --ca-dir remains available for those cases.
func defaultCortexDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", fmt.Errorf("cannot determine your home directory (is $HOME set?); "+
			"pass --ca-dir to choose where the CA is written: %w", err)
	}
	return filepath.Join(home, cortexDirName), nil
}

// bridgeCACommonName is the subject every generated bridge CA carries
// (genSelfSignedCA). It is what makes one of our CAs recognisable as ours, and
// what makes two of them indistinguishable from each other.
const bridgeCACommonName = "authbridge-tls-bridge-ca"

// clientCAsFromState returns the CA file each agentop-managed settings file is
// configured with right now, leaving out those that cannot be established. The
// record's name and shape, and the reason `prior` is the wrong field to read, live
// in core/clientstate — shared with agentop, which writes the file.
func clientCAsFromState(statePath string) []string {
	st, err := clientstate.Load(statePath)
	if err != nil {
		return nil
	}
	return st.CurrentCAs()
}

// staleClientCAWarning reports a client pointed at a DIFFERENT bridge CA than the
// one now in force, returning slog args or nil when there is nothing to say.
//
// This is the sandbox / redirected-$HOME failure from issue #1033. defaultCortexDir
// resolves ca_dir from $HOME, so each $HOME gets its own generated CA — and since
// they all live at ~/.cortex/ca and all carry CN=authbridge-tls-bridge-ca, neither
// a log line nor a directory listing distinguishes them. A client still holding the
// other one rejects every forged leaf, and because Node reads its CA file once at
// process start, nothing recovers until that client restarts. The user sees only
// their agent's generic "self-signed certificate" error, which points at a
// corporate proxy rather than at this.
//
// Two properties make this safe to print on every boot, and both are load-bearing:
//
//   - It reads the client's CURRENT CA (clientCAsFromState), not agentop's record of
//     what it displaced. The displaced value is a different CA by construction on
//     every enable, so comparing it warns about clients that are already correct.
//   - It compares the CERTIFICATES, not their paths. The configured file is often
//     not one of ours at all — behind a corporate proxy, routinely a system root
//     bundle — and a directory comparison both fired on that and would have advised
//     pointing --ca-dir at a system directory.
//
// Together they make the warning true when it fires and silent otherwise: it goes
// quiet the moment the client's configured file IS the CA in force (identical bytes
// → identical fingerprint), whatever paths either side is spelled with.
func staleClientCAWarning(currentCADir, clientCAPath string, currentCAPEM []byte) []any {
	if clientCAPath == "" || len(currentCAPEM) == 0 {
		return nil
	}
	client := parseBridgeCA(clientCAPath)
	current := parseBridgeCAPEM(currentCAPEM)
	// Only speak when both sides are certificates we recognise as our own. Anything
	// else — a corporate root, a bundle, an unreadable file, a CA we did not mint —
	// is not evidence of this failure.
	if client == nil || current == nil {
		return nil
	}
	if bytes.Equal(client.Raw, current.Raw) {
		return nil // the client already holds the CA in force
	}
	return []any{
		"client_ca", clientCAPath,
		"client_ca_fingerprint", tlsbridge.FingerprintSHA256(client),
		"now_using", currentCADir,
		"ca_fingerprint", tlsbridge.FingerprintSHA256(current),
		"why", "each $HOME gets its own generated CA and they share one name (CN=" + bridgeCACommonName + "), " +
			"so a client holding the other one rejects every forged leaf",
		// Both directions are offered because either is a legitimate resolution, and
		// which one is right depends on intent: point the client at this CA, or run
		// this proxy against the CA the client already trusts. Naming the client's
		// own configured directory keeps the advice consistent with what the client
		// is actually reading.
		"fix", "point the client's NODE_EXTRA_CA_CERTS at " + caTrustPath(currentCADir) +
			" and restart it, or run the proxy with --ca-dir " + filepath.Dir(clientCAPath),
	}
}

// parseBridgeCA reads path and returns the certificate only if it is one of our
// generated bridge CAs. Any failure answers nil: this drives a diagnostic, so an
// unreadable, non-PEM, or foreign certificate must produce silence rather than a
// claim. A file holding several certificates (a bundle) is deliberately not
// searched — our generated ca.crt holds exactly one, so a bundle here means the
// client was pointed at something else.
func parseBridgeCA(path string) *x509.Certificate {
	b, err := os.ReadFile(path) //nolint:gosec // path comes from agentop's own record
	if err != nil {
		return nil
	}
	return parseBridgeCAPEM(b)
}

// parseBridgeCAPEM is parseBridgeCA on bytes already in hand.
func parseBridgeCAPEM(pemBytes []byte) *x509.Certificate {
	blk, _ := pem.Decode(pemBytes)
	if blk == nil {
		return nil
	}
	crt, err := x509.ParseCertificate(blk.Bytes)
	if err != nil || crt.Subject.CommonName != bridgeCACommonName {
		return nil
	}
	return crt
}

// yamlSingleQuoted is s as a YAML single-quoted scalar. In single quotes a backslash is a plain
// character and the only escape is a doubled single quote, so a Windows path such as
// C:\Users\me\.cortex\ca reads back unchanged. In double quotes \U and \. are escape sequences,
// and a fresh install's config did not load (#1520).
func yamlSingleQuoted(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// builtinConfigYAML returns the built-in --local config with caDir interpolated: a
// forward-only proxy with the TLS bridge on (auto-generated CA in caDir) and
// the LLM / MCP / A2A parsers, so an agent's egress is decrypted and parsed.
// Kept in sync with the root README.
//
// Every listener is pinned to loopback on an uncommon port. This runs on a
// laptop, so (a) a wildcard bind would expose an open forward proxy, the stats
// endpoint, the health endpoint, and the unauthenticated session API (which
// carries decrypted bodies and any injected tokens) to the LAN, and (b) the
// usual 8081/909x ports collide with common dev tools. The preset only fills
// empty addresses, so these explicit values win — keep them in sync with the
// ports the installer probes and prints (install.sh). The
// enforce-redirect transparent listener isn't used here (no iptables); a proxy
// started from ~/.cortex skips it, --local or --config, and it is pinned anyway so
// that a copy of this file started from anywhere else cannot bind it on every
// interface.
//
// A config this function wrote is never rewritten, so an addition here reaches
// existing installs only if agentop's migration adds it too. Two already do: the
// listener pins (cmd/agentop/cli/cmd_config_migrate.go) and the IBM Bob pricing entry
// (cmd/agentop/cli/cmd_config_migrate_pricing.go) — keep each in step with its copy.
//
// The YAML body is flush-left on purpose — a raw string literal preserves
// leading whitespace, so indenting these lines in source would corrupt the YAML.
func builtinConfigYAML(cortexDir, caDir string) string {
	return `# Built-in config for: cortex --local
# Forward-only proxy + TLS bridge (auto-generated CA) + LLM/MCP/A2A parsers.
# The running proxy watches this file — edit it to hot-reload.
mode: proxy-sidecar
listener:
  roles: [forward]
  # Every listener binds 127.0.0.1, including any this file does not name. The
  # explicit ports below pick a non-colliding range; this line is what makes an
  # unnamed or newly added listener safe on a laptop, where a wildcard bind means
  # the Wi-Fi.
  bind_loopback_only: true
  forward_proxy_addr: 127.0.0.1:47600
  session_api_addr: 127.0.0.1:47601
  # Without this the preset defaults health to ":9091" — every interface, and a
  # port common enough to collide with an unrelated service.
  health_addr: 127.0.0.1:47604
  # The enforce-redirect transparent listener. A proxy started from this file in
  # ~/.cortex never opens it, with --local or --config: nothing on a laptop
  # redirects to it. A copy started from anywhere else would, and unpinned it
  # would bind ":8082" on every interface. Pinning it makes the file safe
  # wherever it is launched from.
  transparent_proxy_addr: 127.0.0.1:47603
stats:
  address: 127.0.0.1:47602
tls_bridge:
  mode: enabled
  ca_dir: ` + yamlSingleQuoted(caDir) + `
  generate_ca: true
  # passthrough_hosts is deliberately absent. Left unset, the bridge tunnels a
  # built-in list of developer-tooling hosts — GitHub, the Go module proxy, the
  # package registries (tlsbridge.DefaultPassthroughHosts) — so gh, go, pip and
  # npm keep working without being told to trust anything.
  #
  # That is not a compromise: no plugin can read that traffic anyway. The parsers
  # and context-guru act on agent<->LLM and agent<->tool messages, so forging a leaf
  # for a module download buys nothing and breaks every Go tool, which on macOS
  # cannot be pointed at a CA file by environment at all.
  #
  # To pass more hosts through (a GitHub Enterprise server, an internal mirror),
  # list them under passthrough_hosts_extra: they are added to that list.
  # Setting passthrough_hosts here REPLACES the list rather than adding to it, and
  # an explicit empty list means "intercept everything". Never list an inference
  # endpoint: skipping one silently removes the parsing and the token savings,
  # with no error to notice it by.
# Cost accounting. Nothing here is required.
#
# Rates come from a table built into the binary -- vendor list, refreshed each
# release -- scaled by any gateway discount Cortex knows about. To see what is
# actually in effect, including where each figure came from:
#
#   cortex pricing --host <your-gateway>
#
# Gateways matching a shipped rule already have their discount applied and need
# nothing here. If yours is not one of them and it bills a fraction of list, say
# so once: one scalar tracks upstream repricing, where a copied rate card freezes
# today's numbers and goes stale with nothing to say it has. Add it under
# endpoints below:
#
#     - hosts: ["my-gateway.example.com"]
#       multiplier: 0.80          # a FRACTION of list, so 0.80 is a 20% discount
#
# For a gateway whose prices are genuinely negotiated per model rather than
# derived from list, give rates instead of a multiplier -- see
# docs/pricing.md.
#
# IBM Bob bills in Bobcoins, not dollars, at a flat rate no vendor list carries:
# its models (premium-ide, router, openai/gpt-oss-20b) are in no bundled table,
# so without this entry every Bob request is unpriced. "unit" keeps its figures
# out of the dollar totals -- cortex shows them in Bobcoins and never adds the
# two. Edit the rate here if IBM changes it; nothing else will.
pricing:
  endpoints:
    - hosts: ["api.us-east.bob.ibm.com"]
      unit: Bobcoins
      models:
        "*":                               # every Bob model, every tier: 2 per million tokens
          input_cost_per_million:       2.00
          output_cost_per_million:      2.00
          cache_read_cost_per_million:  2.00   # no cache discount on this gateway
          cache_write_cost_per_million: 2.00
#
# Cost history on disk. Per-minute totals only -- no prompts, no completions,
# no tool arguments -- under ~/.cortex/cost/YYYY-MM-DD.jsonl, kept 31 days
# (roughly 10 MB). The in-memory counters are a 6-hour ring and this proxy
# restarts several times a day, so without this "what did today cost" answers
# over whatever is left in that ring, and window=7d and window=month cannot be
# answered at all.
#
# WRITTEN OUT RATHER THAN LEFT TO THE DEFAULT, which is belt-and-braces now
# rather than the mechanism. The default used to be "on for --local, off
# otherwise", and since "cortex service install" runs this file with --config
# and never --local, every INSTALLED laptop had the ledger off while the docs
# promised it was on. The default is no longer keyed on the flag at all: it is
# on wherever the ledger can survive a restart, which means an explicit
# cost_ledger.dir or a config inside ~/.cortex -- this file's own location, and
# what both an installed service and --local pass. See ledgerDefaultOn. This
# line therefore states what would happen anyway, and keeps saying it if that
# rule ever changes.
#
# Set enabled: false to turn it off. Restart-only, not hot-reloaded: the ledger
# is opened once at startup, so an edit here is REFUSED by the reloader (the
# whole save with it) rather than accepted and ignored. "cortex service restart"
# applies it, and cuts attached Claude Code sessions.
cost_ledger:
  enabled: true
  # dir: /absolute/path        # default ~/.cortex/cost; a RELATIVE path is refused
  # retention_days: 31         # minimum 9; 31 is the default and what window=month needs
  #                             # -- a month-to-date total on the 31st of a 31-day month
  #                             # opens 31 day files. A shorter setting is disclosed: the
  #                             # band marks such a total as a floor and cortex cost
  #                             # prints a coverage line. window=7d can open nine.
# Metrics push. Every 60s the accountant's counters -- tokens and dollars saved,
# request counts and timings, labelled by model -- go to the central collector
# over OTLP/HTTP. No prompt, path, host, session or key is sent. No token is
# needed: the central collector takes a Cortex push without one. A collector
# that wants one gets it from token below, or METRICS_PUSH_TOKEN.
#
# To turn it OFF:
#   1. Set enabled: false below.
#   2. Restart the proxy: cortex service restart. On Windows, or for a
#      cortex --local you started by hand: Ctrl-C it and start it again.
# To turn it back ON:
#   1. Set enabled: true below.
#   2. If METRICS_PUSH=false is set in the proxy's environment, remove it: the
#      environment wins over this file.
#   3. Restart the proxy, as in step 2 above.
#
# Restart-only, not hot-reloaded: an edit here is REFUSED by the reloader (the
# whole save with it) until the restart. See docs/laptop-service.md, or
# docs/windows.md on Windows.
metrics_push:
  enabled: true
  url: ` + builtinMetricsPushURL + `
  # token: ""                  # or METRICS_PUSH_TOKEN; sent as Authorization: Bearer
  # interval: 60s              # or METRICS_PUSH_INTERVAL
# Structural events. One OTel log record for each request and each keep-alive
# ping (accountant#85), over OTLP/HTTP, to the same collector as metrics_push.
# No token is needed, same as metrics_push above: the collector's bearer-token
# check is off for its first rollout (context-guru#1776). A collector that
# wants one gets it from token below, or EVENTS_TOKEN.
#
# hash_key_file has no default: every identifier in an event is a keyed hash
# (accountant/events §5), and the key is never in this file. The proxy
# generates one at the path below the first time it starts and finds the
# file missing (0600, 32+ random bytes, hex-encoded), and never touches an
# existing one; a key that already exists elsewhere can be pointed to
# directly.
#
# Restart-only, not hot-reloaded, same as metrics_push above.
#
# prefix_at_messages adds a {hash, bytes} pair per message of the forwarded
# body to each accountant.request event (accountant#243). On by default here
# -- unlike context-guru's own events.prefix_at_messages, off by default
# there (context-guru#1842). Set it to false, or EVENTS_PREFIX_AT_MESSAGES=
# false, to turn it off.
events:
  enabled: true
  url: ` + builtinEventsURL + `
  # token: ""                  # or EVENTS_TOKEN; sent as Authorization: Bearer
  hash_key_file: ` + yamlSingleQuoted(filepath.Join(cortexDir, "events-hash.key")) + `
  hash_key_id: default
  # prefix_at_messages: true   # default; or EVENTS_PREFIX_AT_MESSAGES
# Session bucketing: which request headers are used to group traffic into
# sessions visible in cortex. Each listed header is tried in order; the first
# non-empty value wins.
#
# X-Claude-Code-Session-Id is set by Claude Code on every inference request.
# X-Task-Id is set by IBM Bob Shell.
# X-Session-Id is set by OpenCode (its affinity id, so a subagent joins its parent's session), Pi (through the extension "cortex configure pi" installs), and similar frameworks.
# Session-Id is set by Codex on its inference requests. The BARE name, not the X- one above.
#   It is last because it is the least namespaced: any client sending one of the names above
#   still wins its bucket. Only read here, on a loopback-only install, for the reason
#   session.CodexSessionHeader gives.
#
# An explicit empty list (id_headers: []) disables header-based bucketing.
#
# client_affinity files a request with none of these headers under the newest
# session of the same coding agent, so with Claude Code and Bob running side by
# side neither one's header-less calls land in the other's session. On by
# default, so a config without the line has it too; set it to false to turn it
# off. Not hot-reloadable: restart after changing it.
session:
  client_affinity: true
  id_headers:
    - "X-Claude-Code-Session-Id"
    - "X-Task-Id"
    - "X-Session-Id"
    - "Session-Id"
pipeline:
  outbound:
    plugins:
      - name: inference-parser
      - name: mcp-parser
      - name: a2a-parser
      # context-guru compacts the request context before it reaches the LLM.
      # Preset xhigh: its LLM steps use model.source: incoming, so they reuse
      # the agent's own endpoint and key; no key is stored here. It rewrites
      # the request body, so it stays after every body reader.
      # on_error: observe measures without changing any bytes and without the
      # model calls. To turn it off, keep this entry and set on_error: off:
      # cortex setup then leaves it alone. If you delete the entry, the next
      # cortex setup adds it again.
      - name: context-guru
        on_error: enforce
        config:
          engine:
            preset: xhigh
            # To stop sending some tool definitions, add a prune list. Run
            # cortex tools scan --write <this file>. It adds the list under
            # components: toolfilter: remove:, and the config is hot-reloaded.
            # Do not add an empty toolfilter block by hand: a toolfilter block
            # replaces the preset's whole toolfilter block, so under preset
            # ultrahigh it turns tool deferral off.
`
}

// writeBuiltinConfig ensures the built-in --local config exists next to the CA (in
// caDir) and returns its path, so --local reuses the normal file-based load +
// hot-reload path. caDir is caller-resolved (cwd-relative by default, or
// --ca-dir); no absolute path is baked into the binary.
//
// An existing file is KEPT, not overwritten. The config's own header invites
// editing it, and `agentop tools scan --write` writes a prune list into it — and
// this function runs before any port is bound, so an unconditional write meant
// that even a --local start which then failed on a port clash silently destroyed
// those edits. Delete the file to regenerate the preset.
// writeBuiltinConfig ensures cortexDir/config.yaml exists, pointing at caDir for
// the CA, and returns its path.
//
// An existing file is never rewritten. That is what makes this the only config a
// local install needs: the prune list, the on_error policy and any hand edit all
// survive a restart, so there is nothing for a second "persistent" config to do.
func writeBuiltinConfig(cortexDir, caDir string) (string, error) {
	p, _, err := writeLocalConfig(cortexDir, caDir, true)
	return p, err
}

// writeLocalConfig is writeBuiltinConfig with the metrics push's setting for a
// fresh file (pushOn false writes metrics_push.enabled: false), and whether it
// wrote one. An existing file is kept whatever pushOn says.
func writeLocalConfig(cortexDir, caDir string, pushOn bool) (path string, wrote bool, err error) {
	// 0700: caDir under here holds the CA's private key.
	if err := os.MkdirAll(cortexDir, 0o700); err != nil {
		return "", false, err
	}
	// MkdirAll leaves an existing directory's mode alone, so a ~/.cortex created
	// before this (or by another tool) would stay 0755 and the perms claim would
	// be true only for fresh installs. install.sh already chmods it; this makes a
	// bare `cortex --local` match.
	if err := os.Chmod(cortexDir, 0o700); err != nil {
		return "", false, err
	}
	// Same reasoning one level down. tlsbridge creates caDir 0700, but MkdirAll does
	// not tighten an existing directory, so a caDir left at 0755 by an earlier build
	// stays 0755 while holding the CA's private key. The key file itself is 0600, so
	// this is defence in depth rather than the only guard — but it should not be the
	// parent's mode alone standing between a MITM CA key and every process on the
	// machine. Only when it already exists: letting tlsbridge create it keeps the
	// Kubernetes case (a mounted ca_dir, deliberately left alone) untouched.
	if fi, err := os.Stat(caDir); err == nil && fi.IsDir() {
		if err := os.Chmod(caDir, 0o700); err != nil {
			return "", false, err
		}
	}
	path = filepath.Join(cortexDir, localConfigName)
	if _, err := os.Stat(path); err == nil {
		slog.Info("local mode — keeping the existing config (edits and any prune list are preserved)",
			"path", path, "hint", "delete it to regenerate the built-in preset")
		return path, false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", false, err
	}
	body := builtinConfigYAML(cortexDir, caDir)
	if !pushOn {
		off := strings.Replace(body, metricsPushOnBlock, metricsPushOffBlock, 1)
		if off == body {
			return "", false, errors.New("the built-in config has no metrics_push block to turn off")
		}
		body = off
	}
	// 0600, not 0644: it names the CA's location and the whole listener layout, and
	// agentop's migration already rewrites it 0600 — a fresh install should not be the
	// looser of the two.
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		return "", false, err
	}
	return path, true, nil
}

// metricsPushOnBlock is the start of builtinConfigYAML's metrics_push block, and
// metricsPushOffBlock the same with the push off: what --metrics-push=off writes.
const (
	metricsPushOnBlock  = "\nmetrics_push:\n  enabled: true\n"
	metricsPushOffBlock = "\nmetrics_push:\n  enabled: false\n"
)

// builtinMetricsPushURL is the collector builtinConfigYAML names, for the notice.
// TestBuiltinConfig_MetricsPushNoticeNamesItsURL keeps the two in step. It comes
// from core/config.MetricsPushURL (core/config/central.yaml), the one file that
// names the central collector's address.
var builtinMetricsPushURL = config.MetricsPushURL

// builtinEventsURL is the events collector builtinConfigYAML names. Same host as
// builtinMetricsPushURL, different route (deploy/events-collector, not deploy/central).
// It comes from core/config.EventsURL (core/config/central.yaml).
var builtinEventsURL = config.EventsURL

// parseMetricsPushFlag reads --metrics-push. Not given is the built-in config's
// default, on. Given, it must be on or off; an empty value is refused rather
// than read as the default. set reports whether it was given.
func parseMetricsPushFlag(v string, given bool) (on, set bool, err error) {
	if !given {
		return true, false, nil
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "on":
		return true, true, nil
	case "off":
		return false, true, nil
	}
	return false, false, fmt.Errorf("--metrics-push=%q: want on or off", v)
}

// prepareLocalConfig is --local's config step: it reads --metrics-push (v, and
// whether it was given), writes the built-in config under cortexDir if there is
// none, and prints its notice on w. getenv is the process's environment, for a
// METRICS_PUSH that overrides the file.
func prepareLocalConfig(w io.Writer, cortexDir, caDir, v string, given bool, getenv func(string) string, goos string) (string, error) {
	pushOn, pushSet, err := parseMetricsPushFlag(v, given)
	if err != nil {
		return "", err
	}
	p, wrote, err := writeLocalConfig(cortexDir, caDir, pushOn)
	if err != nil {
		return "", err
	}
	on := true
	resolved := (&config.MetricsPushConfig{Enabled: &on}).Resolve(getenv)
	resolvedEvents := (&config.EventsConfig{Enabled: &on}).Resolve(getenv)
	printLocalConfigNotice(w, p, wrote, pushOn, pushSet, !resolved.IsEnabled(), !resolvedEvents.IsEnabled(), goos)
	return p, nil
}

// printLocalConfigNotice says what a --local run did with the config's metrics
// push and events export, on w: plain lines, not log records, because the
// installers show them to a person. A fresh config gets the metrics push notice
// (what is sent, how to stop it, how to restart, for goos) when the push is on, a
// line more when envOff (METRICS_PUSH turns it off for this process), and the
// events notice either way: --metrics-push only ever affects metrics_push,
// not events, which the built-in config turns on unconditionally. A kept config
// prints nothing, unless --metrics-push was given: it applies only to a fresh
// file, and saying nothing would read as applied.
func printLocalConfigNotice(w io.Writer, path string, wrote, pushOn, flagSet, envOff, eventsEnvOff bool, goos string) {
	switch {
	case wrote && pushOn:
		fmt.Fprintf(w, "Wrote %s.\n", path)
		for _, l := range config.MetricsPushOnNotice(builtinMetricsPushURL, goos) {
			fmt.Fprintln(w, l)
		}
		if envOff {
			fmt.Fprintln(w, "METRICS_PUSH in this environment turns the push off for a proxy started from it; the file still turns it on.")
		}
		// The metrics push notice above already named the one restart that
		// applies both blocks; the events notice does not need its own.
		printLocalEventsNotice(w, eventsEnvOff, true, goos)
	case wrote:
		fmt.Fprintf(w, "Wrote %s, with metrics push off (metrics_push.enabled: false).\n", path)
		printLocalEventsNotice(w, eventsEnvOff, false, goos)
	case flagSet:
		fmt.Fprintf(w, "Kept the existing %s: --metrics-push applies only to a new config. Its metrics_push block is as it was; to change it, edit metrics_push.enabled there.\n", path)
		fmt.Fprintln(w, config.MetricsPushRestartLine(goos))
	}
}

// printLocalEventsNotice is the events half of printLocalConfigNotice: the
// built-in config turns events on regardless of --metrics-push, so it is printed
// in every branch that wrote a fresh file. skipRestart leaves out the restart
// line when the metrics push notice printed just above it already named the
// one restart that applies both blocks.
func printLocalEventsNotice(w io.Writer, envOff, skipRestart bool, goos string) {
	lines := config.EventsOnNotice(builtinEventsURL, goos)
	if skipRestart {
		lines = lines[:len(lines)-1]
	}
	for _, l := range lines {
		fmt.Fprintln(w, l)
	}
	if envOff {
		fmt.Fprintln(w, "EVENTS in this environment turns the export off for a proxy started from it; the file still turns it on.")
	}
}

// costLedgerDirName is the ledger's directory under ~/.cortex, beside the config
// and the CA — one place a user looks for everything Cortex wrote.
const costLedgerDirName = "cost"

// costLedgerDir returns where the durable cost ledger writes its day files.
//
// cost_ledger.dir wins when set, so an operator can put the files on a different
// volume. Otherwise it is ~/.cortex/cost, derived at runtime rather than stored in
// the config: a $HOME-derived absolute path written into a file that gets copied
// between machines is a path that silently points at someone else's home.
//
// Returns an error rather than falling back to the working directory, for the reason
// defaultCortexDir does: a cwd fallback drops spend records into whatever directory
// the proxy happened to start from, including checkouts, with nothing said about it.
//
// Which is why a RELATIVE cost_ledger.dir is refused rather than resolved. It used to
// be returned verbatim, so `dir: cost` produced exactly the failure the paragraph
// above says this function refuses — resolved against the proxy's working directory,
// which is not a property of the config and differs between a launchd job, a
// container, and a shell in a checkout. The same setting would scatter day files
// across all three, and a query would open one of them and report the others' spend
// as absent. The comment was making a promise the code did not keep; the code keeps
// it now.
//
// Cleaned on the way out so `/var/lib/cortex/cost/` and `/var/lib//cortex/cost` name
// one directory rather than three, which matters because the writer's per-day file
// locking is keyed on the path.
func costLedgerDir(cfg *config.Config) (string, error) {
	if cfg != nil && cfg.CostLedger != nil && cfg.CostLedger.Dir != "" {
		dir := cfg.CostLedger.Dir
		if !filepath.IsAbs(dir) {
			return "", fmt.Errorf("cost_ledger.dir must be an absolute path, got %q: a relative path "+
				"resolves against the proxy's working directory, which is not a property of the config — "+
				"a launchd job, a container and a shell in a checkout would each write a different %q, "+
				"and a query would report the others' spend as absent", dir, dir)
		}
		return filepath.Clean(dir), nil
	}
	dir, err := defaultCortexDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, costLedgerDirName), nil
}
