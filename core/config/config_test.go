package config

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
)

// --- Preset Tests ---

func TestApplyPreset_EnvoySidecar(t *testing.T) {
	cfg := &Config{Mode: ModeEnvoySidecar}
	ApplyPreset(cfg)
	if cfg.Listener.ExtProcAddr != ":9090" {
		t.Errorf("ext_proc_addr = %q, want :9090", cfg.Listener.ExtProcAddr)
	}
	if cfg.Listener.SessionAPIAddr != ":9094" {
		t.Errorf("session_api_addr = %q, want :9094", cfg.Listener.SessionAPIAddr)
	}
}

func TestApplyPreset_ProxySidecar(t *testing.T) {
	cfg := &Config{Mode: ModeProxySidecar}
	ApplyPreset(cfg)
	if cfg.Listener.ReverseProxyAddr != ":8080" {
		t.Errorf("reverse_proxy_addr = %q, want :8080", cfg.Listener.ReverseProxyAddr)
	}
	if cfg.Listener.ForwardProxyAddr != ":8081" {
		t.Errorf("forward_proxy_addr = %q, want :8081", cfg.Listener.ForwardProxyAddr)
	}
}

func TestListenerConfig_ActiveRoles(t *testing.T) {
	both := ListenerConfig{}.ActiveRoles()
	if !both[RoleReverse] || !both[RoleForward] {
		t.Errorf("empty Roles should default to both, got %v", both)
	}
	fwd := ListenerConfig{Roles: []string{RoleForward}}.ActiveRoles()
	if fwd[RoleReverse] || !fwd[RoleForward] {
		t.Errorf("roles=[forward] should be forward-only, got %v", fwd)
	}
	rev := ListenerConfig{Roles: []string{RoleReverse}}.ActiveRoles()
	if !rev[RoleReverse] || rev[RoleForward] {
		t.Errorf("roles=[reverse] should be reverse-only, got %v", rev)
	}
}

func TestApplyPreset_ProxySidecar_ForwardOnly(t *testing.T) {
	cfg := &Config{Mode: ModeProxySidecar, Listener: ListenerConfig{Roles: []string{RoleForward}}}
	ApplyPreset(cfg)
	if cfg.Listener.ReverseProxyAddr != "" {
		t.Errorf("forward-only must not fill reverse_proxy_addr, got %q", cfg.Listener.ReverseProxyAddr)
	}
	if cfg.Listener.ForwardProxyAddr != ":8081" {
		t.Errorf("forward_proxy_addr = %q, want :8081", cfg.Listener.ForwardProxyAddr)
	}
	if cfg.Listener.TransparentProxyAddr != ":8082" {
		t.Errorf("transparent_proxy_addr = %q, want :8082", cfg.Listener.TransparentProxyAddr)
	}
}

func TestApplyPreset_ProxySidecar_ReverseOnly(t *testing.T) {
	cfg := &Config{Mode: ModeProxySidecar, Listener: ListenerConfig{Roles: []string{RoleReverse}}}
	ApplyPreset(cfg)
	if cfg.Listener.ReverseProxyAddr != ":8080" {
		t.Errorf("reverse_proxy_addr = %q, want :8080", cfg.Listener.ReverseProxyAddr)
	}
	if cfg.Listener.ForwardProxyAddr != "" {
		t.Errorf("reverse-only must not fill forward_proxy_addr, got %q", cfg.Listener.ForwardProxyAddr)
	}
	if cfg.Listener.TransparentProxyAddr != "" {
		t.Errorf("reverse-only must not fill transparent_proxy_addr, got %q", cfg.Listener.TransparentProxyAddr)
	}
}

func TestApplyPreset_UserOverride(t *testing.T) {
	cfg := &Config{
		Mode:     ModeEnvoySidecar,
		Listener: ListenerConfig{ExtProcAddr: ":19090"}, // user override
	}
	ApplyPreset(cfg)
	if cfg.Listener.ExtProcAddr != ":19090" {
		t.Errorf("user override lost: ext_proc_addr = %q", cfg.Listener.ExtProcAddr)
	}
}

// --- Validation Tests ---

func TestValidate_MissingMode(t *testing.T) {
	cfg := &Config{}
	if err := Validate(cfg); err == nil {
		t.Error("expected error for missing mode")
	}
}

func TestValidate_InvalidMode(t *testing.T) {
	cfg := &Config{Mode: "invalid"}
	if err := Validate(cfg); err == nil {
		t.Error("expected error for invalid mode")
	}
}

func TestValidate_InvalidListenerCombo(t *testing.T) {
	cfg := &Config{
		Mode:     ModeEnvoySidecar,
		Listener: ListenerConfig{ReverseProxyAddr: ":8080"}, // invalid for envoy-sidecar
	}
	if err := Validate(cfg); err == nil {
		t.Error("expected error for envoy-sidecar + reverse_proxy_addr")
	}
}

func TestValidate_ProxySidecarRoles(t *testing.T) {
	// forward-only: reverse_proxy_backend is NOT required.
	if err := Validate(&Config{Mode: ModeProxySidecar, Listener: ListenerConfig{Roles: []string{RoleForward}}}); err != nil {
		t.Errorf("forward-only should not require reverse_proxy_backend: %v", err)
	}
	// reverse role without backend: error.
	if err := Validate(&Config{Mode: ModeProxySidecar, Listener: ListenerConfig{Roles: []string{RoleReverse}}}); err == nil {
		t.Error("reverse role without reverse_proxy_backend should error")
	}
	// reverse-only with backend: ok.
	if err := Validate(&Config{Mode: ModeProxySidecar, Listener: ListenerConfig{Roles: []string{RoleReverse}, ReverseProxyBackend: "http://app"}}); err != nil {
		t.Errorf("reverse-only with backend should be valid: %v", err)
	}
	// unknown role: error.
	if err := Validate(&Config{Mode: ModeProxySidecar, Listener: ListenerConfig{Roles: []string{"sideways"}, ReverseProxyBackend: "http://app"}}); err == nil {
		t.Error("unknown role should error")
	}
	// tls_bridge enabled without the forward role: error (it only affects outbound).
	if err := Validate(&Config{
		Mode:      ModeProxySidecar,
		Listener:  ListenerConfig{Roles: []string{RoleReverse}, ReverseProxyBackend: "http://app"},
		TLSBridge: &TLSBridgeConfig{Mode: "enabled", CADir: "/tmp/ca"},
	}); err == nil {
		t.Error("tls_bridge enabled without forward role should error")
	}
	// tls_bridge enabled WITH the forward role: ok.
	if err := Validate(&Config{
		Mode:      ModeProxySidecar,
		Listener:  ListenerConfig{Roles: []string{RoleForward}},
		TLSBridge: &TLSBridgeConfig{Mode: "enabled", CADir: "/tmp/ca"},
	}); err != nil {
		t.Errorf("tls_bridge with forward role should be valid: %v", err)
	}
}

func TestValidate_ValidConfigs(t *testing.T) {
	withPipeline := func(c *Config) *Config {
		c.Pipeline = PipelineConfig{
			Inbound:  PipelineStageConfig{Plugins: []PluginEntry{{Name: "jwt-validation"}}},
			Outbound: PipelineStageConfig{Plugins: []PluginEntry{{Name: "token-exchange"}}},
		}
		return c
	}
	for _, cfg := range []*Config{
		withPipeline(&Config{Mode: ModeEnvoySidecar}),
		withPipeline(&Config{Mode: ModeProxySidecar, Listener: ListenerConfig{ReverseProxyBackend: "http://upstream"}}),
	} {
		if err := Validate(cfg); err != nil {
			t.Errorf("unexpected error for mode %s: %v", cfg.Mode, err)
		}
	}
}

// TestValidate_EmptyPipelineAllowed pins the "empty pipeline = pass-through"
// contract. An operator who wants to run AuthBridge without inbound
// validation (e.g. for testing, or asymmetric deployments where only
// outbound token exchange is desired) should be able to do so without
// adding a new opt-in config item. WarnEmptyPipelines emits a startup
// WARN so the open-proxy condition is still visible in logs.
//
// Previously this case was a hard rejection. The schema-migration
// scenario it guarded against (operators upgrading from the pre-migration
// top-level schema and silently landing on an empty pipeline) is now
// surfaced by the WARN log instead of by a boot failure.
func TestValidate_EmptyPipelineAllowed(t *testing.T) {
	cfg := &Config{Mode: ModeEnvoySidecar}
	if err := Validate(cfg); err != nil {
		t.Fatalf("empty pipeline should be allowed, got: %v", err)
	}
}

func TestValidate_EmptyOutboundPipelineAllowed(t *testing.T) {
	cfg := &Config{
		Mode: ModeEnvoySidecar,
		Pipeline: PipelineConfig{
			Inbound: PipelineStageConfig{Plugins: []PluginEntry{{Name: "jwt-validation"}}},
			// Outbound intentionally empty
		},
	}
	if err := Validate(cfg); err != nil {
		t.Fatalf("empty outbound pipeline should be allowed, got: %v", err)
	}
}

// PluginEntry's UnmarshalYAML treats `config: null` as no config at
// all. A literal null must not be forwarded to Configurable-gate as
// four bytes "null" — that would spuriously reject non-Configurable
// plugins that the operator explicitly authored with a null config
// (e.g. to emphasize "no settings").
func TestPluginEntry_NullConfigIsTreatedAsUnset(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `mode: envoy-sidecar
pipeline:
  inbound:
    plugins:
      - name: jwt-validation
      - name: a2a-parser
        config: null
  outbound:
    plugins:
      - token-exchange
`
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	entries := cfg.Pipeline.Inbound.Plugins
	if len(entries) != 2 {
		t.Fatalf("entries len = %d, want 2", len(entries))
	}
	if len(entries[1].Config) != 0 {
		t.Errorf("a2a-parser Config = %q, want empty after config: null normalization",
			entries[1].Config)
	}
}

// --- Load Tests ---

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `mode: envoy-sidecar
listener:
  ext_proc_addr: "${TEST_ADDR}"
`
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	os.Setenv("TEST_ADDR", ":19090")
	defer os.Unsetenv("TEST_ADDR")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Mode != ModeEnvoySidecar {
		t.Errorf("mode = %q, want envoy-sidecar", cfg.Mode)
	}
	if cfg.Listener.ExtProcAddr != ":19090" {
		t.Errorf("ext_proc_addr = %q, want expanded value", cfg.Listener.ExtProcAddr)
	}
}

// --- PluginEntry YAML parsing ---

// Pipeline configs continue to accept bare plugin names. Bare names
// mean "this plugin with no config," which is the right behavior for
// parsers (a2a-parser / mcp-parser / inference-parser) — they don't
// implement Configurable and have nothing to configure.
func TestPluginEntry_BareStringForm(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `mode: envoy-sidecar
pipeline:
  inbound:
    plugins:
      - jwt-validation
      - a2a-parser
  outbound:
    plugins:
      - token-exchange
`
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	inbound := cfg.Pipeline.Inbound.Plugins
	if len(inbound) != 2 {
		t.Fatalf("inbound len = %d, want 2", len(inbound))
	}
	if inbound[0].Name != "jwt-validation" || len(inbound[0].Config) != 0 {
		t.Errorf("inbound[0] = %+v, want {jwt-validation, nil config}", inbound[0])
	}
	if inbound[1].Name != "a2a-parser" || len(inbound[1].Config) != 0 {
		t.Errorf("inbound[1] = %+v, want {a2a-parser, nil config}", inbound[1])
	}
}

// The richer form captures config as a raw JSON subtree. The framework
// doesn't interpret it; the plugin decodes against its own typed
// struct. Assert the bytes round-trip the operator's YAML faithfully
// (scalars preserved, nested maps intact) because that's the contract
// plugins rely on for DisallowUnknownFields decoding.
func TestPluginEntry_FullForm(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `mode: envoy-sidecar
pipeline:
  inbound:
    plugins:
      - name: jwt-validation
        id: jwt-validation
        config:
          issuer: "http://keycloak.example/realms/rossoctl"
          bypass_paths:
            - /healthz
            - /.well-known/*
          nested:
            count: 3
            enabled: true
`
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	entries := cfg.Pipeline.Inbound.Plugins
	if len(entries) != 1 {
		t.Fatalf("entries len = %d, want 1", len(entries))
	}
	e := entries[0]
	if e.Name != "jwt-validation" || e.ID != "jwt-validation" {
		t.Errorf("name/id = %q/%q, want jwt-validation/jwt-validation", e.Name, e.ID)
	}
	var decoded map[string]any
	if err := json.Unmarshal(e.Config, &decoded); err != nil {
		t.Fatalf("config JSON parse: %v\nbytes: %s", err, e.Config)
	}
	if decoded["issuer"] != "http://keycloak.example/realms/rossoctl" {
		t.Errorf("issuer round-trip lost: %v", decoded["issuer"])
	}
	paths, ok := decoded["bypass_paths"].([]any)
	if !ok || len(paths) != 2 {
		t.Errorf("bypass_paths = %v, want 2-element list", decoded["bypass_paths"])
	}
	nested, ok := decoded["nested"].(map[string]any)
	if !ok {
		t.Fatalf("nested lost shape: %v", decoded["nested"])
	}
	if got, want := nested["count"], float64(3); got != want {
		t.Errorf("nested.count = %v, want 3", got)
	}
	if nested["enabled"] != true {
		t.Errorf("nested.enabled = %v, want true", nested["enabled"])
	}
}

// ID stays empty when omitted; callers default to Name themselves (at
// Build time, which this test does not exercise).
func TestPluginEntry_IDOmittedStaysEmpty(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `mode: envoy-sidecar
pipeline:
  inbound:
    plugins:
      - name: jwt-validation
`
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	e := cfg.Pipeline.Inbound.Plugins[0]
	if e.ID != "" {
		t.Errorf("omitted id = %q, want empty (defaulting happens at Build)", e.ID)
	}
}

// --- Credential file helpers ---

func TestReadCredentialFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "client-id.txt")
	if err := os.WriteFile(path, []byte("  my-client-id\n"), 0600); err != nil {
		t.Fatal(err)
	}
	v, err := ReadCredentialFile(path)
	if err != nil {
		t.Fatalf("ReadCredentialFile: %v", err)
	}
	if v != "my-client-id" {
		t.Errorf("got %q, want %q (trimmed)", v, "my-client-id")
	}
}

func TestReadCredentialFile_Missing(t *testing.T) {
	_, err := ReadCredentialFile(filepath.Join(t.TempDir(), "does-not-exist"))
	if err == nil {
		t.Error("expected error for missing file")
	}
}

func TestReadCredentialFile_Empty(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "empty.txt")
	if err := os.WriteFile(path, []byte{}, 0600); err != nil {
		t.Fatal(err)
	}
	_, err := ReadCredentialFile(path)
	if err == nil {
		t.Error("expected error for empty file")
	}
}

func TestWaitForCredentialFile_ContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := WaitForCredentialFile(ctx, filepath.Join(t.TempDir(), "never"))
	if err == nil {
		t.Error("expected error when ctx cancels before file appears")
	}
}

// heartbeatLog cancels its ctx on the first credential-file heartbeat.
type heartbeatLog struct {
	cancel context.CancelFunc
	path   string
	seen   *atomic.Bool
}

func (h heartbeatLog) Enabled(context.Context, slog.Level) bool { return true }
func (h heartbeatLog) Handle(_ context.Context, r slog.Record) error {
	if r.Message != "credential file still not available" {
		return nil
	}
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "path" && a.Value.String() == h.path {
			h.seen.Store(true)
			h.cancel()
		}
		return true
	})
	return nil
}
func (h heartbeatLog) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h heartbeatLog) WithGroup(string) slog.Handler      { return h }

// TestWaitForCredentialFile_HeartbeatFires verifies that the heartbeat WARN
// names the missing file while it is absent: the wait ends only when the
// heartbeat's log record cancels its ctx.
func TestWaitForCredentialFile_HeartbeatFires(t *testing.T) {
	orig := heartbeatInterval
	heartbeatInterval = time.Nanosecond
	defer func() { heartbeatInterval = orig }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	path := filepath.Join(t.TempDir(), "never")
	var seen atomic.Bool
	prev := slog.Default()
	slog.SetDefault(slog.New(heartbeatLog{cancel: cancel, path: path, seen: &seen}))
	defer slog.SetDefault(prev)

	_, err := WaitForCredentialFile(ctx, path)
	if err == nil {
		t.Error("expected error when ctx cancels before file appears")
	}
	if !seen.Load() {
		t.Error("the wait ended without a heartbeat naming the file")
	}
}

// --- SessionConfig tri-state ---

func TestSessionConfig_SessionEnabled(t *testing.T) {
	trueP := func(b bool) *bool { return &b }

	tests := []struct {
		name string
		cfg  SessionConfig
		want bool
	}{
		{"unset defaults to true", SessionConfig{Enabled: nil}, true},
		{"explicit true", SessionConfig{Enabled: trueP(true)}, true},
		{"explicit false", SessionConfig{Enabled: trueP(false)}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.cfg.SessionEnabled(); got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

// TestSessionConfig_SessionIDHeaders covers the nil-versus-empty distinction
// that decides whether per-session bucketing is on. Unset must default to the
// headers of the agents we support — the feature is useless to the operator who
// never heard of it if they have to name a header first. An explicit empty list
// is the off switch, mirroring how tls_bridge.passthrough_hosts treats an empty
// list as a deliberate instruction rather than "unset".
//
// The default list is asserted in order, because the order is a precedence rule
// over clients: a request carrying both headers must bucket under the Claude
// Code id. Adding an agent appends to this list rather than reordering it.
func TestSessionConfig_SessionIDHeaders(t *testing.T) {
	tests := []struct {
		name string
		cfg  SessionConfig
		want []string
	}{
		{"unset defaults to the supported agent headers, Claude Code first", SessionConfig{}, []string{session.ClaudeCodeSessionHeader, session.BobSessionHeader}},
		{"explicit empty list disables bucketing", SessionConfig{IDHeaders: []string{}}, nil},
		{"explicit list is used verbatim", SessionConfig{IDHeaders: []string{"X-Other-Agent-Session"}}, []string{"X-Other-Agent-Session"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.cfg.SessionIDHeaders()
			if len(got) != len(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("got %v, want %v", got, tt.want)
				}
			}
		})
	}
}

// TestSessionConfig_SessionIDHeadersFor pins the deployment-aware default: a loopback-only
// install also reads the two generic names — X-Session-Id and Codex's bare Session-Id —
// which is the laptop installer's list; any other deployment gets SessionIDHeaders' own
// default; and an explicit list, empty included, is used as it is either way.
//
// ORDER IS ASSERTED, not just membership, because it is a precedence rule: the two generic
// names come last so a client sending a dedicated header still wins its bucket.
func TestSessionConfig_SessionIDHeadersFor(t *testing.T) {
	laptop := []string{
		session.ClaudeCodeSessionHeader,
		session.BobSessionHeader,
		session.SessionIDHeader,
		session.CodexSessionHeader,
	}
	cluster := []string{session.ClaudeCodeSessionHeader, session.BobSessionHeader}
	tests := []struct {
		name         string
		cfg          SessionConfig
		loopbackOnly bool
		want         []string
	}{
		{"unset, loopback only", SessionConfig{}, true, laptop},
		{"unset, not loopback only", SessionConfig{}, false, cluster},
		{"explicit list, loopback only", SessionConfig{IDHeaders: []string{"X-Other-Agent-Session"}}, true, []string{"X-Other-Agent-Session"}},
		{"explicit list, not loopback only", SessionConfig{IDHeaders: []string{"X-Other-Agent-Session"}}, false, []string{"X-Other-Agent-Session"}},
		{"explicit empty list, loopback only", SessionConfig{IDHeaders: []string{}}, true, []string{}},
		{"explicit empty list, not loopback only", SessionConfig{IDHeaders: []string{}}, false, []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.cfg.SessionIDHeadersFor(tt.loopbackOnly)
			if len(got) != len(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("got %v, want %v", got, tt.want)
				}
			}
		})
	}
}

// TestSessionConfig_InClusterDefaultDoesNotReadGenericHeaders pins the in-cluster default to
// what it was before OpenCode support. X-Session-Id is a generic name: the IBAC demo agent
// (cortex-demos/ibac/agent) sends it on its tool calls with an id it minted. Read by default, that
// filed its http_post into an empty session, where IBAC found no user intent and, under
// no_intent_policy: allow, let the exfiltration through.
//
// Codex's bare Session-Id is held to the same rule, and more strictly — it is the less
// namespaced of the two, so an in-cluster workload is likelier to send it for its own
// reasons. Both are loopback-only by default; the exfiltration above is what the rule costs
// when it is broken.
func TestSessionConfig_InClusterDefaultDoesNotReadGenericHeaders(t *testing.T) {
	generic := []string{session.SessionIDHeader, session.CodexSessionHeader}
	for _, got := range [][]string{SessionConfig{}.SessionIDHeadersFor(false), SessionConfig{}.SessionIDHeaders()} {
		for _, h := range got {
			for _, bad := range generic {
				if h == bad {
					t.Errorf("default id_headers = %v: an in-cluster deployment must not read %s", got, bad)
				}
			}
		}
	}
}

// TestSessionConfig_IDHeadersParsesFromYAML pins the YAML key name, since an
// operator's config file is the only interface to this and a renamed key fails
// silently as "unset".
func TestSessionConfig_IDHeadersParsesFromYAML(t *testing.T) {
	var cfg Config
	src := "session:\n  id_headers:\n    - X-Claude-Code-Session-Id\n    - X-Other-Agent-Session\n"
	if err := yaml.Unmarshal([]byte(src), &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	got := cfg.Session.SessionIDHeaders()
	if len(got) != 2 || got[0] != session.ClaudeCodeSessionHeader || got[1] != "X-Other-Agent-Session" {
		t.Fatalf("session.id_headers parsed as %v, want both headers in order", got)
	}
}

// TestPluginEntry_OnError covers the three accepted policy values plus
// the omitted case. An invalid policy must fail loud at YAML parse
// time so operators catch typos before the pod boots.
func TestPluginEntry_OnError(t *testing.T) {
	cases := []struct {
		name     string
		yaml     string
		want     pipeline.ErrorPolicy
		wantFail bool
	}{
		{"enforce explicit", "enforce", pipeline.ErrorPolicyEnforce, false},
		{"observe", "observe", pipeline.ErrorPolicyObserve, false},
		{"off", "off", pipeline.ErrorPolicyOff, false},
		{"typo rejected", "observer", "", true},
		{"upper rejected", "ENFORCE", "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.yaml")
			content := "mode: envoy-sidecar\n" +
				"pipeline:\n" +
				"  inbound:\n" +
				"    plugins:\n" +
				"      - name: custom-guardrail\n" +
				"        on_error: " + c.yaml + "\n"
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if c.wantFail {
				if err == nil {
					t.Fatalf("expected parse error for on_error=%q", c.yaml)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			got := cfg.Pipeline.Inbound.Plugins[0].OnError
			if got != c.want {
				t.Errorf("OnError = %q, want %q", got, c.want)
			}
		})
	}
}

// TestPluginEntry_OnError_Omitted verifies the empty-string default.
// Resolved() should treat an absent on_error as enforce; the parsed
// field itself stays empty so round-tripping YAML doesn't invent a
// value the operator didn't write.
func TestPluginEntry_OnError_Omitted(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := "mode: envoy-sidecar\n" +
		"pipeline:\n" +
		"  inbound:\n" +
		"    plugins:\n" +
		"      - name: custom-guardrail\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	got := cfg.Pipeline.Inbound.Plugins[0].OnError
	if got != "" {
		t.Errorf("omitted OnError parsed as %q, want empty", got)
	}
	if got.Resolved() != pipeline.ErrorPolicyEnforce {
		t.Errorf("Resolved() of empty = %q, want enforce", got.Resolved())
	}
}

// --- mTLS config ---

// MTLSConfig.Validate accepts the two named modes plus empty (which
// resolves to permissive). Anything else is rejected so a typo in
// the YAML doesn't silently fall through to "no TLS."
func TestMTLSConfig_Validate(t *testing.T) {
	cases := []struct {
		name    string
		cfg     *MTLSConfig
		wantErr bool
	}{
		{"nil — fine, no mTLS", nil, false},
		{"empty mode — permissive default", &MTLSConfig{}, false},
		{"explicit permissive", &MTLSConfig{Mode: MTLSModePermissive}, false},
		{"explicit strict", &MTLSConfig{Mode: MTLSModeStrict}, false},
		{"unknown mode", &MTLSConfig{Mode: "loose"}, true},
		{"typo PERMISSIVE", &MTLSConfig{Mode: "PERMISSIVE"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if (err != nil) != tc.wantErr {
				t.Errorf("Validate = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

// ResolvedMode applies the empty-string default. Locks the
// MTLSModePermissive default so a future code change can't silently
// flip it.
func TestMTLSConfig_ResolvedMode(t *testing.T) {
	cases := []struct {
		name string
		cfg  *MTLSConfig
		want MTLSMode
	}{
		{"nil → permissive", nil, MTLSModePermissive},
		{"empty mode → permissive", &MTLSConfig{}, MTLSModePermissive},
		{"explicit strict stays strict", &MTLSConfig{Mode: MTLSModeStrict}, MTLSModeStrict},
		{"explicit permissive stays permissive", &MTLSConfig{Mode: MTLSModePermissive}, MTLSModePermissive},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cfg.ResolvedMode(); got != tc.want {
				t.Errorf("ResolvedMode = %q, want %q", got, tc.want)
			}
		})
	}
}

// Load preserves the mtls.mode value; SVID material is sourced from the
// SPIFFE Provider (see TestSPIFFEConfig_Defaults) and is no longer part
// of the mtls block.
func TestLoad_MTLS_ModeOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `mode: proxy-sidecar
listener:
  reverse_proxy_addr: ":8080"
  forward_proxy_addr: ":8081"
  reverse_proxy_backend: "http://localhost:8001"
mtls:
  mode: strict
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.MTLS == nil {
		t.Fatal("MTLS unexpectedly nil")
	}
	if cfg.MTLS.Mode != MTLSModeStrict {
		t.Errorf("Mode = %q, want strict", cfg.MTLS.Mode)
	}
}

// Load surfaces an unknown mode as a configuration error rather than
// silently ignoring it (which would leave operators thinking they
// have mTLS when they don't).
func TestLoad_MTLS_UnknownModeRejected(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `mode: proxy-sidecar
listener:
  reverse_proxy_addr: ":8080"
  forward_proxy_addr: ":8081"
  reverse_proxy_backend: "http://localhost:8001"
mtls:
  mode: loose
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("Load: expected error on unknown mtls.mode")
	}
}

// --- SPIFFE config ---

// Load applies SPIFFE defaults that match the file layout spiffe-helper
// used to write: the SPIRE agent socket path, mirror-files-on, and /opt mirror
// directory. JWT audience lives on the per-plugin tokenexchange.identity
// block now, not here.
func TestSPIFFEConfig_Defaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `mode: proxy-sidecar
listener:
  reverse_proxy_addr: ":8080"
  forward_proxy_addr: ":8081"
  reverse_proxy_backend: "http://localhost:8001"
spiffe: {}
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.SPIFFE == nil {
		t.Fatal("SPIFFE block missing")
	}
	if cfg.SPIFFE.Socket != "unix:///spiffe-workload-api/spire-agent.sock" {
		t.Errorf("Socket = %q, want default", cfg.SPIFFE.Socket)
	}
	if cfg.SPIFFE.MirrorFiles == nil || !*cfg.SPIFFE.MirrorFiles {
		t.Error("MirrorFiles should default true")
	}
	if cfg.SPIFFE.MirrorDir != "/opt" {
		t.Errorf("MirrorDir = %q, want /opt", cfg.SPIFFE.MirrorDir)
	}
}

// SPIFFEConfig.Validate rejects sockets that aren't unix:// URLs. The
// Workload API only speaks over a unix domain socket in our deployment
// model; a tcp:// or http:// scheme is almost certainly an operator
// typo and should fail loud at startup rather than at first dial.
func TestSPIFFEConfig_Validate_BadSocket(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `mode: proxy-sidecar
listener:
  reverse_proxy_addr: ":8080"
  forward_proxy_addr: ":8081"
  reverse_proxy_backend: "http://localhost:8001"
spiffe:
  socket: "tcp://oops"
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("expected validation error for non-unix:// socket")
	}
}

// A config that doesn't mention spiffe at all should still load —
// today's deployments without the new block must keep working.
func TestSPIFFEConfig_NotPresent_NoError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `mode: proxy-sidecar
listener:
  reverse_proxy_addr: ":8080"
  forward_proxy_addr: ":8081"
  reverse_proxy_backend: "http://localhost:8001"
mtls:
  mode: permissive
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.SPIFFE != nil {
		t.Errorf("SPIFFE should be nil when block not present, got %+v", cfg.SPIFFE)
	}
}

// TestLoad_UnknownMTLSFields_Ignored pins back-compat for in-flight chart
// configs that still carry the legacy mtls.cert_file / key_file / bundle_file
// keys. After the SPIFFE Provider migration (Task 7) those fields are gone
// from MTLSConfig, but yaml.v3's default decoder silently drops unknown keys
// — this test fails loudly if a future change tightens the loader to
// reject unknowns (e.g. by adding KnownFields(true)) and would otherwise
// break running deployments mid-migration.
func TestLoad_UnknownMTLSFields_Ignored(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `mode: proxy-sidecar
listener:
  reverse_proxy_addr: ":8080"
  forward_proxy_addr: ":8081"
  reverse_proxy_backend: "http://localhost:8001"
mtls:
  mode: permissive
  cert_file: /opt/svid.pem
  key_file: /opt/svid_key.pem
  bundle_file: /opt/svid_bundle.pem
spiffe: {}
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load should ignore unknown mtls.cert_file/key_file/bundle_file, got %v", err)
	}
	if cfg.MTLS == nil {
		t.Fatal("mtls block missing after load")
	}
	if cfg.MTLS.Mode != MTLSModePermissive {
		t.Errorf("mtls.mode = %q, want %q", cfg.MTLS.Mode, MTLSModePermissive)
	}
}

// --- TLS bridge config ---

// The tls_bridge block decodes into TLSBridgeConfig and Load surfaces it.
func TestConfig_TLSBridgeBlockDecodes(t *testing.T) {
	y := []byte("mode: proxy-sidecar\n" +
		"tls_bridge:\n" +
		"  mode: enabled\n" +
		"  ca_dir: /etc/authbridge/tls-bridge-ca\n" +
		"  passthrough_hosts: [\"pinned.example.com\"]\n" +
		"  passthrough_hosts_extra: [\"github.example.com\", \"*.registry.example.com\"]\n" +
		"  ports: [443, 9443]\n")
	p := filepath.Join(t.TempDir(), "cfg.yaml")
	if err := os.WriteFile(p, y, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.TLSBridge == nil || cfg.TLSBridge.Mode != "enabled" || cfg.TLSBridge.CADir != "/etc/authbridge/tls-bridge-ca" {
		t.Fatalf("tls_bridge block did not decode: %+v", cfg.TLSBridge)
	}
	if len(cfg.TLSBridge.PassthroughHosts) != 1 || len(cfg.TLSBridge.Ports) != 2 {
		t.Fatalf("passthrough_hosts/ports did not decode: %+v", cfg.TLSBridge)
	}
	if len(cfg.TLSBridge.PassthroughHostsExtra) != 2 || cfg.TLSBridge.PassthroughHostsExtra[0] != "github.example.com" {
		t.Fatalf("passthrough_hosts_extra did not decode: %+v", cfg.TLSBridge.PassthroughHostsExtra)
	}
}

func TestTLSBridgeConfig_Validate(t *testing.T) {
	cases := []struct {
		name    string
		cfg     TLSBridgeConfig
		wantErr bool
	}{
		{"valid empty", TLSBridgeConfig{}, false},
		{"valid disabled", TLSBridgeConfig{Mode: "disabled"}, false},
		{"valid enabled with ca_dir", TLSBridgeConfig{Mode: "enabled", CADir: "/etc/authbridge/tls-bridge-ca"}, false},
		{"bad mode", TLSBridgeConfig{Mode: "external"}, true},
		{"enabled without ca_dir", TLSBridgeConfig{Mode: "enabled"}, true},
		{"valid ports", TLSBridgeConfig{Ports: []int{443, 8443, 9443}}, false},
		{"port zero", TLSBridgeConfig{Ports: []int{0}}, true},
		{"fail_closed enabled", TLSBridgeConfig{Mode: "enabled", CADir: "/tmp/ca", FailClosed: true}, false},
		{"fail_closed without the bridge", TLSBridgeConfig{FailClosed: true}, true},
		{"fail_closed with upstream_insecure", TLSBridgeConfig{Mode: "enabled", CADir: "/tmp/ca", FailClosed: true, UpstreamInsecure: true}, true},
		{"port too high", TLSBridgeConfig{Ports: []int{70000}}, true},
		{"port negative", TLSBridgeConfig{Ports: []int{-1}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if (err != nil) != tc.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestForceLocalhost(t *testing.T) {
	cases := map[string]string{
		":9094":             "127.0.0.1:9094",
		"0.0.0.0:9094":      "127.0.0.1:9094",
		"[::]:9094":         "127.0.0.1:9094",
		"127.0.0.1:9094":    "127.0.0.1:9094",
		"":                  "",
		"no-port-malformed": "no-port-malformed", // left as-is; bind surfaces the error
	}
	for in, want := range cases {
		if got := forceLocalhost(in); got != want {
			t.Errorf("forceLocalhost(%q) = %q, want %q", in, got, want)
		}
	}
}

// With the bridge enabled, the session API is restricted to loopback so
// other pods can't scrape decrypted bodies. The rule lives in ApplyPreset
// (it must run after the ":9094" default; see TestTLSBridge_SessionAPILoopback
// WhenAddrUnset), so this test drives Load + ApplyPreset like the binaries do.
func TestLoad_TLSBridgeHardensSessionAPI(t *testing.T) {
	cfg := loadFrom(t, "mode: proxy-sidecar\n"+
		"listener:\n"+
		"  session_api_addr: \":9094\"\n"+
		"tls_bridge:\n"+
		"  mode: enabled\n"+
		"  ca_dir: /etc/authbridge/tls-bridge-ca\n")
	if cfg.Listener.SessionAPIAddr != "127.0.0.1:9094" {
		t.Errorf("session_api_addr = %q, want 127.0.0.1:9094 (bridge on => loopback)", cfg.Listener.SessionAPIAddr)
	}
}

// Absent mtls block leaves cfg.MTLS nil — today's behavior, no TLS.
func TestLoad_MTLS_AbsentBlock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `mode: proxy-sidecar
listener:
  reverse_proxy_addr: ":8080"
  forward_proxy_addr: ":8081"
  reverse_proxy_backend: "http://localhost:8001"
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.MTLS != nil {
		t.Errorf("MTLS = %+v, want nil (absent block)", cfg.MTLS)
	}
}

// TestSessionConfig_ClientAffinity pins the default (on) and the YAML key an operator
// writes to turn it off. Unset must mean on whether the key, the session block, or both
// are missing: a config written before the key existed has neither, and it is never
// regenerated.
func TestSessionConfig_ClientAffinity(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want bool
	}{
		{"no session block", "mode: proxy-sidecar\n", true},
		{"empty session block", "session: {}\n", true},
		{"session block without the key", "session:\n  id_headers: [X-Task-Id]\n", true},
		{"explicit true", "session:\n  client_affinity: true\n", true},
		{"explicit false", "session:\n  client_affinity: false\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var cfg Config
			if err := yaml.Unmarshal([]byte(tt.yaml), &cfg); err != nil {
				t.Fatal(err)
			}
			if got := cfg.Session.ClientAffinityEnabled(); got != tt.want {
				t.Errorf("ClientAffinityEnabled() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestListenerConfig_ResponsesWebSockets pins the default (parse) and every value an
// operator can write. Unset must mean parse with or without a listener block: every
// laptop config already on disk predates the key, and the built-in one is never
// regenerated.
func TestListenerConfig_ResponsesWebSockets(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want string
	}{
		{"no listener block", "mode: proxy-sidecar\n", ResponsesWebSocketsParse},
		{"listener block without the key", "listener:\n  roles: [forward]\n", ResponsesWebSocketsParse},
		{"parse", "listener:\n  responses_websockets: parse\n", ResponsesWebSocketsParse},
		{"decline", "listener:\n  responses_websockets: decline\n", ResponsesWebSocketsDecline},
		{"forward", "listener:\n  responses_websockets: forward\n", ResponsesWebSocketsForward},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var cfg Config
			if err := yaml.Unmarshal([]byte(tt.yaml), &cfg); err != nil {
				t.Fatal(err)
			}
			if got := cfg.Listener.ResponsesWebSocketsMode(); got != tt.want {
				t.Errorf("ResponsesWebSocketsMode() = %q, want %q", got, tt.want)
			}
		})
	}
}

// A misspelt mode is refused at startup rather than read as the default: an operator
// who wrote "declined" asked for something, and silently parsing would ignore them.
func TestValidate_ResponsesWebSockets(t *testing.T) {
	for _, v := range []string{"", ResponsesWebSocketsParse, ResponsesWebSocketsDecline, ResponsesWebSocketsForward} {
		cfg := &Config{Mode: ModeProxySidecar, Listener: ListenerConfig{
			Roles:               []string{RoleForward},
			ResponsesWebSockets: v,
		}}
		if err := validateListeners(cfg); err != nil {
			t.Errorf("%q: unexpected error %v", v, err)
		}
	}
	cfg := &Config{Mode: ModeProxySidecar, Listener: ListenerConfig{
		Roles:               []string{RoleForward},
		ResponsesWebSockets: "declined",
	}}
	if err := validateListeners(cfg); err == nil || !strings.Contains(err.Error(), "responses_websockets") {
		t.Errorf("a misspelt mode: err = %v, want one naming listener.responses_websockets", err)
	}
}

// v0.9.4 shipped decline_responses_websockets, so a config that still sets it keeps
// working as it did: true declines, and false forwards, which under #1488 is a real
// forward. Only setting it beside responses_websockets is refused, since the two can
// disagree and neither should silently win.
func TestLoad_DeprecatedDeclineKeyStillApplies(t *testing.T) {
	for _, tc := range []struct {
		body, want string
	}{
		{"  decline_responses_websockets: true\n", ResponsesWebSocketsDecline},
		{"  decline_responses_websockets: false\n", ResponsesWebSocketsForward},
	} {
		path := filepath.Join(t.TempDir(), "c.yaml")
		body := "mode: proxy-sidecar\nlistener:\n  roles: [forward]\n" + tc.body
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := validateListeners(cfg); err != nil {
			t.Errorf("%q: unexpected error %v", tc.body, err)
		}
		if got := cfg.Listener.ResponsesWebSocketsMode(); got != tc.want {
			t.Errorf("%q: ResponsesWebSocketsMode() = %q, want %q", tc.body, got, tc.want)
		}
	}

	path := filepath.Join(t.TempDir(), "c.yaml")
	body := "mode: proxy-sidecar\nlistener:\n  roles: [forward]\n  decline_responses_websockets: true\n  responses_websockets: parse\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err == nil {
		err = validateListeners(cfg)
	}
	if err == nil || !strings.Contains(err.Error(), "both set") {
		t.Errorf("both keys set: err = %v, want a refusal naming both", err)
	}
}

// TestListenerConfig_EgressGuard pins the default (off) and the block that arms
// it. Unset must mean off with or without a listener block: a sidecar's ordinary
// upstreams live in exactly the refused space, so a config predating the key
// turning the guard on would break the deployment it was written for.
func TestListenerConfig_EgressGuard(t *testing.T) {
	var noBlock Config
	if err := yaml.Unmarshal([]byte("mode: proxy-sidecar\n"), &noBlock); err != nil {
		t.Fatal(err)
	}
	if noBlock.Listener.EgressGuard != nil {
		t.Error("no listener block: EgressGuard is non-nil, want off")
	}

	var armed Config
	if err := yaml.Unmarshal([]byte("listener:\n  egress_guard:\n    enabled: true\n    permit_cidrs: [\"127.0.0.1/32\", \"10.0.0.0/8\"]\n"), &armed); err != nil {
		t.Fatal(err)
	}
	g := armed.Listener.EgressGuard
	if g == nil || !g.Enabled {
		t.Fatalf("armed config: EgressGuard = %+v, want enabled", g)
	}
	if len(g.PermitCIDRs) != 2 || g.PermitCIDRs[0] != "127.0.0.1/32" || g.PermitCIDRs[1] != "10.0.0.0/8" {
		t.Errorf("PermitCIDRs = %v, want the two configured prefixes", g.PermitCIDRs)
	}

	var presentButOff Config
	if err := yaml.Unmarshal([]byte("listener:\n  egress_guard:\n    enabled: false\n"), &presentButOff); err != nil {
		t.Fatal(err)
	}
	if g := presentButOff.Listener.EgressGuard; g == nil || g.Enabled {
		t.Errorf("explicit false: EgressGuard = %+v, want present and disabled", g)
	}
}

// TestLoad_PreAffinityLaptopConfigGetsClientAffinity loads a laptop config written before
// session.client_affinity existed — no session block at all, which is what every install
// made before it still has on disk. With affinity off, Bob Shell's header-less startup
// probes and task-classifier completions were filed under a concurrent Claude Code session.
func TestLoad_PreAffinityLaptopConfigGetsClientAffinity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := `mode: proxy-sidecar
listener:
  roles: [forward]
  bind_loopback_only: true
  forward_proxy_addr: 127.0.0.1:47600
  session_api_addr: 127.0.0.1:47601
pipeline:
  outbound:
    plugins:
      - name: inference-parser
`
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.Session.ClientAffinityEnabled() {
		t.Error("a config with no session block loads with client affinity off, want on")
	}
}

// MemoryLimitBytes: nil block and explicit zero are off; a positive limit
// converts to bytes. The local-install default is COMPUTED here, never
// written into the stored config: the reloader compares the active config
// against a fresh disk load on every reload, so a boot-time cfg.Memory
// assignment would refuse every reload on a local install.
func TestMemoryLimitBytes(t *testing.T) {
	if got := (&Config{}).MemoryLimitBytes(false); got != 0 {
		t.Errorf("nil memory block off a local install: limit = %d, want 0", got)
	}
	c := &Config{}
	if got := c.MemoryLimitBytes(true); got != DefaultLocalMemoryLimitMB<<20 {
		t.Errorf("nil memory block on a local install: limit = %d, want the %dMB default", got, DefaultLocalMemoryLimitMB)
	}
	if c.Memory != nil {
		t.Error("computing the local default mutated the stored config — a reload would refuse it")
	}
	if got := (&Config{Memory: &MemoryConfig{}}).MemoryLimitBytes(true); got != 0 {
		t.Errorf("empty memory block on a local install: limit = %d, want 0 (explicit zero is off)", got)
	}
	if got := (&Config{Memory: &MemoryConfig{LimitMB: 1024}}).MemoryLimitBytes(false); got != 1024<<20 {
		t.Errorf("limit 1024MB = %d bytes, want %d", got, 1024<<20)
	}
}
