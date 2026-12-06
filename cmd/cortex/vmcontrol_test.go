//go:build include_driver_moca

package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/cortex/cmd/cortex/internal/vmcontrol"
	"github.com/rossoctl/cortex/core/listener/egressguard"
)

func envMap(kv ...string) func(string) string {
	m := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return func(k string) string { return m[k] }
}

// controlEnv is a valid moca environment plus overrides, so each test below
// varies one setting at a time.
func controlEnv(kv ...string) func(string) string {
	m := map[string]string{
		envControlSock: "/run/c.sock",
		envControlUIDs: "0",
		envEgressAllow: "api.github.com:443",
	}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return func(k string) string { return m[k] }
}

func TestResolveControlConfig(t *testing.T) {
	cases := []struct {
		name    string
		getenv  func(string) string
		wantErr string // "" = no error; matched as a substring
		wantOn  bool
	}{
		{
			name:   "unset socket: off, tenancy not even read",
			getenv: envMap(envTenancy, "multi"),
		},
		{
			name:   "single tenancy",
			getenv: controlEnv(envTenancy, "single"),
			wantOn: true,
		},
		{
			name:    "multi tenancy is a boot failure naming the variable",
			getenv:  controlEnv(envTenancy, "multi"),
			wantErr: envTenancy,
		},
		{
			name:    "unknown tenancy value names the variable",
			getenv:  controlEnv(envTenancy, "dual"),
			wantErr: envTenancy,
		},
		{
			name:    "socket without uids is a misconfiguration",
			getenv:  envMap(envControlSock, "/run/c.sock"),
			wantErr: envControlUIDs,
		},
		{
			name:    "socket and uids without an allow list is a misconfiguration",
			getenv:  envMap(envControlSock, "/run/c.sock", envControlUIDs, "0"),
			wantErr: envEgressAllow,
		},
		{
			name:    "a blank allow list is a misconfiguration",
			getenv:  controlEnv(envEgressAllow, " , "),
			wantErr: envEgressAllow,
		},
		{
			name:    "a non-integer uid names the variable",
			getenv:  controlEnv(envControlUIDs, "0,root"),
			wantErr: envControlUIDs,
		},
		{
			name:    "a negative uid is refused",
			getenv:  controlEnv(envControlUIDs, "-1"),
			wantErr: envControlUIDs,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cc, err := resolveControlConfig(tc.getenv)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if (cc.Socket != "") != tc.wantOn {
					t.Errorf("on = %v (socket %q), want %v", cc.Socket != "", cc.Socket, tc.wantOn)
				}
				return
			}
			if err == nil {
				t.Fatalf("want an error naming %s, got config %+v", tc.wantErr, cc)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error %q does not name %s", err, tc.wantErr)
			}
		})
	}

	// The uid list parses comma-separated with whitespace, and the allow
	// list lands in the config with moca's grammar.
	cc, err := resolveControlConfig(controlEnv(envControlUIDs, "0, 501 ,2",
		envEgressAllow, " api.github.com:443 , b.test:80"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cc.AllowedUIDs) != 3 || cc.AllowedUIDs[0] != 0 || cc.AllowedUIDs[1] != 501 || cc.AllowedUIDs[2] != 2 {
		t.Errorf("uids = %v, want [0 501 2]", cc.AllowedUIDs)
	}
	if !cc.Allow.Allows("api.github.com:443", "tcp") || !cc.Allow.Allows("b.test:80", "http") {
		t.Errorf("allow list does not answer both entries: %+v", cc.Allow)
	}
}

// With no socket, MOCA_EGRESS_ALLOW is ignored, and the log says so. With the
// socket, the list is read and there is no warning.
func TestResolveControlConfigWarnsOnIgnoredAllow(t *testing.T) {
	var buf bytes.Buffer
	restore := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(restore) })

	cc, err := resolveControlConfig(envMap(envEgressAllow, "a.test:443"))
	if err != nil || cc.Socket != "" || cc.Allow != nil {
		t.Fatalf("no socket: got %+v, %v; want the channel off and no list", cc, err)
	}
	if !strings.Contains(buf.String(), envEgressAllow+" is set") {
		t.Fatalf("no socket: no warning that %s is ignored; log: %q", envEgressAllow, buf.String())
	}

	buf.Reset()
	cc, err = resolveControlConfig(controlEnv(envEgressAllow, "a.test:443"))
	if err != nil || cc.Allow == nil {
		t.Fatalf("socket set: got %+v, %v; want the list read", cc, err)
	}
	if strings.Contains(buf.String(), envEgressAllow) {
		t.Fatalf("socket set: warned about %s; log: %q", envEgressAllow, buf.String())
	}
}

func TestResolveControlConfigLimits(t *testing.T) {
	cc, err := resolveControlConfig(controlEnv(envMaxConnsPerVM, "2", envMaxRequestsPerSession, " 3 "))
	if err != nil || cc.Limits.MaxConnsPerVM != 2 || cc.Limits.MaxRequestsPerSession != 3 {
		t.Fatalf("limits = %+v, %v; want 2 and 3", cc.Limits, err)
	}
	if cc, err := resolveControlConfig(controlEnv()); err != nil || cc.Limits.MaxConnsPerVM != 0 || cc.Limits.MaxRequestsPerSession != 0 {
		t.Errorf("unset caps = %+v, %v; want zero, for vmcontrol's defaults", cc.Limits, err)
	}
	for _, name := range []string{envMaxConnsPerVM, envMaxRequestsPerSession} {
		for _, bad := range []string{"0", "-1", "ten"} {
			if _, err := resolveControlConfig(controlEnv(name, bad)); err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("%s=%q: error %v, want one naming the variable", name, bad, err)
			}
		}
	}
}

// The timeout, resolver and permit settings take moca's defaults when unset,
// and the response-header timeout follows the idle timeout.
func TestResolveControlConfigDefaults(t *testing.T) {
	cc, err := resolveControlConfig(controlEnv())
	if err != nil {
		t.Fatal(err)
	}
	if cc.Limits.IdleTimeout != 300*time.Second {
		t.Errorf("idle timeout = %v, want 300s", cc.Limits.IdleTimeout)
	}
	if cc.ResponseHeaderTimeout != 300*time.Second {
		t.Errorf("response header timeout = %v, want the idle value", cc.ResponseHeaderTimeout)
	}
	if cc.Resolver != "" {
		t.Errorf("resolver = %q, want the default resolver", cc.Resolver)
	}
	if cc.PermitCIDRs != nil {
		t.Errorf("permit cidrs = %v, want none", cc.PermitCIDRs)
	}

	cc, err = resolveControlConfig(controlEnv(envIdleTimeout, "7"))
	if err != nil {
		t.Fatal(err)
	}
	if cc.Limits.IdleTimeout != 7*time.Second || cc.ResponseHeaderTimeout != 7*time.Second {
		t.Errorf("idle=7: timeouts = %v and %v, want 7s and 7s", cc.Limits.IdleTimeout, cc.ResponseHeaderTimeout)
	}

	cc, err = resolveControlConfig(controlEnv(envIdleTimeout, "7", envRespHeaderTimeout, "9"))
	if err != nil {
		t.Fatal(err)
	}
	if cc.Limits.IdleTimeout != 7*time.Second || cc.ResponseHeaderTimeout != 9*time.Second {
		t.Errorf("idle=7, resp=9: timeouts = %v and %v, want 7s and 9s", cc.Limits.IdleTimeout, cc.ResponseHeaderTimeout)
	}
}

// Each bad value is refused at start-up with the setting's name, and the
// permit-CIDR error prints no value.
func TestResolveControlConfigBadValues(t *testing.T) {
	cases := []struct {
		name   string
		getenv func(string) string
	}{
		{"idle 0", controlEnv(envIdleTimeout, "0")},
		{"idle -1", controlEnv(envIdleTimeout, "-1")},
		{"idle 1.5", controlEnv(envIdleTimeout, "1.5")},
		{"idle abc", controlEnv(envIdleTimeout, "abc")},
		{"resp 0", controlEnv(envRespHeaderTimeout, "0")},
		{"resp -1", controlEnv(envRespHeaderTimeout, "-1")},
		{"resp 1.5", controlEnv(envRespHeaderTimeout, "1.5")},
		{"resp abc", controlEnv(envRespHeaderTimeout, "abc")},
		{"idle overflow", controlEnv(envIdleTimeout, "9223372037")},
		{"resp overflow", controlEnv(envRespHeaderTimeout, "9223372038")},
		{"resolver without port", controlEnv(envResolver, "10.0.0.1")},
		{"resolver empty port", controlEnv(envResolver, ":")},
		{"permit cidrs with a bad item", controlEnv(envPermitCIDRs, "10.0.0.0/8,bogus")},
	}
	names := []string{envIdleTimeout, envRespHeaderTimeout, envResolver, envPermitCIDRs}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := resolveControlConfig(tc.getenv)
			if err == nil {
				t.Fatal("want an error")
			}
			named := false
			for _, name := range names {
				if strings.Contains(err.Error(), name) {
					named = true
				}
			}
			if !named {
				t.Errorf("error %q names no setting variable", err)
			}
		})
	}
	// The permit-CIDR error prints no value.
	_, err := resolveControlConfig(controlEnv(envPermitCIDRs, "10.0.0.0/8,bogus"))
	if err == nil {
		t.Fatal("want an error")
	}
	if !strings.Contains(err.Error(), envPermitCIDRs) {
		t.Errorf("permit cidrs: error %q does not name the variable", err)
	}
	if strings.Contains(err.Error(), "10.0.0.0/8") || strings.Contains(err.Error(), "bogus") {
		t.Errorf("permit cidrs: error %q prints a value", err)
	}
}

// A credential setting without MOCA_EGRESS_CREDENTIALS_URL is a start-up
// error naming both; with the URL set, all eight are read with no error.
func TestCredentialSettingsNeedURL(t *testing.T) {
	names := []string{
		"MOCA_EGRESS_CREDENTIALS_TOKEN_FILE",
		"MOCA_EGRESS_CREDENTIALS_CA",
		"MOCA_EGRESS_CREDENTIALS_TIMEOUT",
		"MOCA_EGRESS_NONE_TTL_S",
		"MOCA_EGRESS_CA_CERT_FILE",
		"MOCA_EGRESS_CA_KEY_FILE",
		"MOCA_EGRESS_UPSTREAM_CA",
	}
	for _, name := range names {
		_, err := resolveControlConfig(controlEnv(name, "x"))
		if err == nil || !strings.Contains(err.Error(), name+" is set but "+envCredentialsURL+" is not") {
			t.Errorf("%s: error %v, want %q", name, err, name+" is set but "+envCredentialsURL+" is not")
		}
	}
	if _, err := resolveControlConfig(controlEnv(envCredentialsURL, "https://creds.test")); err != nil {
		t.Errorf("url alone: %v, want no error", err)
	}
	// The two numeric settings need a value that parses now that they are
	// read; the file names take any string.
	values := map[string]string{envCredentialsTimeout: "8", envNoneTTL: "8"}
	for _, name := range names {
		v, ok := values[name]
		if !ok {
			v = "x"
		}
		if _, err := resolveControlConfig(controlEnv(envCredentialsURL, "https://creds.test", name, v)); err != nil {
			t.Errorf("%s with the url: %v, want no error", name, err)
		}
	}
}

// With the URL set, the settings land in the config: the file defaults come
// from CREDENTIALS_DIRECTORY when the explicit variable is not set, the
// API-CA default counts only when the file exists, and the timeout and none
// TTL take their defaults.
func TestResolveCredentialSettings(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"egress-token", "egress-ca.crt", "egress-ca.key"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cc, err := resolveControlConfig(controlEnv(envCredentialsURL, "https://creds.test", envCredDir, dir))
	if err != nil {
		t.Fatal(err)
	}
	want := vmcontrol.CredentialSettings{
		URL:            "https://creds.test",
		TokenFile:      filepath.Join(dir, "egress-token"),
		Timeout:        vmcontrol.DefaultCredTimeout,
		NoneTTL:        60 * time.Second,
		LeafCACertFile: filepath.Join(dir, "egress-ca.crt"),
		LeafCAKeyFile:  filepath.Join(dir, "egress-ca.key"),
	}
	if cc.Creds != want {
		t.Errorf("creds = %+v, want %+v (no api-ca file: CA must stay empty)", cc.Creds, want)
	}
	if cc.MocaCACertFile != filepath.Join(dir, "egress-ca.crt") || cc.MocaCAKeyFile != filepath.Join(dir, "egress-ca.key") {
		t.Errorf("moca CA files = %q, %q; want the directory defaults", cc.MocaCACertFile, cc.MocaCAKeyFile)
	}
	if cc.UpstreamCA != "" {
		t.Errorf("upstream CA = %q, want empty", cc.UpstreamCA)
	}

	// The API-CA default applies only when moca deployed the file.
	apiCA := filepath.Join(dir, "egress-api-ca.crt")
	if err := os.WriteFile(apiCA, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cc, err = resolveControlConfig(controlEnv(envCredentialsURL, "https://creds.test", envCredDir, dir)); err != nil || cc.Creds.CA != apiCA {
		t.Errorf("api-ca default: %v, CA = %q", err, cc.Creds.CA)
	}

	// An explicit variable wins over the file default.
	if cc, err = resolveControlConfig(controlEnv(envCredentialsURL, "https://creds.test", envCredDir, dir,
		envCredentialsTokenFile, "/explicit/token")); err != nil || cc.Creds.TokenFile != "/explicit/token" {
		t.Errorf("explicit token file: %v, %+v", err, cc.Creds)
	}

	// The timeout and none TTL parse; the none TTL passes through as read,
	// and NewCredClient clamps it to 5-300 s.
	cc, err = resolveControlConfig(controlEnv(envCredentialsURL, "https://creds.test",
		envCredentialsTimeout, "7", envNoneTTL, "1"))
	if err != nil || cc.Creds.Timeout != 7*time.Second || cc.Creds.NoneTTL != 1*time.Second {
		t.Errorf("timeout 7, none ttl 1: %+v, %v; want 7 s and 1 s as read", cc.Creds, err)
	}
	if cc, err = resolveControlConfig(controlEnv(envCredentialsURL, "https://creds.test", envNoneTTL, "999")); err != nil || cc.Creds.NoneTTL != 999*time.Second {
		t.Errorf("none ttl 999: %+v, %v; want 999 s as read", cc.Creds, err)
	}
	for _, bad := range []string{"0", "-1", "abc"} {
		if _, err := resolveControlConfig(controlEnv(envCredentialsURL, "https://creds.test", envNoneTTL, bad)); err == nil || !strings.Contains(err.Error(), envNoneTTL) {
			t.Errorf("none ttl %q: error %v, want one naming the variable", bad, err)
		}
	}
}

// A lone "*" is moca's allow-all; "*" beside another entry is refused.
func TestAllowStarAndMix(t *testing.T) {
	cc, err := resolveControlConfig(controlEnv(envEgressAllow, "*"))
	if err != nil {
		t.Fatal(err)
	}
	if !cc.AllowAll || cc.Allow != nil {
		t.Errorf("star: allowAll=%v, allow=%v; want true and nil", cc.AllowAll, cc.Allow)
	}
	if _, err := resolveControlConfig(controlEnv(envEgressAllow, "*,example.com")); err == nil || !strings.Contains(err.Error(), envEgressAllow) {
		t.Errorf("mixed star: error %v, want one naming %s", err, envEgressAllow)
	}
}

// With allow-all, the guard permits ordinary and private addresses and still
// refuses the never-permitted tier: link-local, cloud metadata, broadcast.
func TestGuardSettingsAllowAll(t *testing.T) {
	permit, opts := guardSettings(controlConfig{Socket: "/run/c.sock", AllowAll: true}, false)
	g, err := egressguard.New(permit, opts...)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, pass := range []string{"10.0.0.1:443", "127.0.0.1:443", "1.1.1.1:443"} {
		if _, err := g.CheckAddr(ctx, "tcp", pass); err != nil {
			t.Errorf("CheckAddr(%s) = %v, want permitted", pass, err)
		}
	}
	for _, refuse := range []string{"169.254.169.254:80", "100.100.100.200:80", "168.63.129.16:80", "255.255.255.255:80"} {
		if _, err := g.CheckAddr(ctx, "tcp", refuse); err == nil {
			t.Errorf("CheckAddr(%s) permitted, want refused", refuse)
		}
	}
}

// The egress allow list's sources: the config field wins, the parsed
// MOCA_EGRESS_ALLOW fills an empty field, allow-all means no matcher, and
// the config field keeps its strict grammar ("*" refused).
func TestEgressAllowerSources(t *testing.T) {
	allow, n, err := egressAllower([]string{"cfg.test:443"}, controlConfig{})
	if err != nil || !allow.Allows("cfg.test:443", "tcp") || n != 1 {
		t.Errorf("config wins: %v, %d, %v", allow, n, err)
	}
	list, _, perr := vmcontrol.ParseAllow("env.test:443")
	if perr != nil {
		t.Fatal(perr)
	}
	allow, _, err = egressAllower(nil, controlConfig{Allow: list})
	if err != nil || !allow.Allows("env.test:443", "tcp") {
		t.Errorf("env list: %v, %v", allow, err)
	}
	if allow, _, _ := egressAllower(nil, controlConfig{AllowAll: true}); allow != nil {
		t.Errorf("allow-all: %v, want no matcher", allow)
	}
	if allow, _, _ := egressAllower(nil, controlConfig{}); allow != nil {
		t.Errorf("nothing set: %v, want nil", allow)
	}
	if _, _, err := egressAllower([]string{"*"}, controlConfig{}); err == nil {
		t.Error(`egress_allow_hosts ["*"]: want the strict grammar to refuse it`)
	}
}

// The driver needs the egress guard when it has guard settings; main holds
// no moca string, so the check lives here.
func TestCheckGuard(t *testing.T) {
	cc := controlConfig{Socket: "/run/c.sock"}
	if err := checkGuard(cc, false); err == nil || !strings.Contains(err.Error(), envControlSock) {
		t.Errorf("guard off: error %v, want one naming %s", err, envControlSock)
	}
	if err := checkGuard(cc, true); err != nil {
		t.Errorf("guard on: %v, want no error", err)
	}
	if err := checkGuard(controlConfig{}, false); err != nil {
		t.Errorf("no socket: %v, want no error", err)
	}
}

// guardSettings with no socket gives main nothing: the guard stays as the
// config alone built it.
func TestGuardSettingsOff(t *testing.T) {
	if permit, opts := guardSettings(controlConfig{}, false); permit != nil || opts != nil {
		t.Errorf("no socket: %v, %v; want nil, nil", permit, opts)
	}
}

// A configured listener.egress_allow_hosts wins over MOCA_EGRESS_ALLOW="*"
// (egressAllower's rule), so the wildcard adds no guard permits: a configured
// name that resolves into private space stays refused (#2384 review).
func TestGuardSettingsConfiguredListWins(t *testing.T) {
	permit, _ := guardSettings(controlConfig{Socket: "/run/c.sock", AllowAll: true}, true)
	g, err := egressguard.New(permit)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.CheckAddr(context.Background(), "tcp", "10.0.0.8:443"); err == nil {
		t.Error("CheckAddr(10.0.0.8) with a configured allow list and MOCA_EGRESS_ALLOW=* permitted, want refused")
	}
}
