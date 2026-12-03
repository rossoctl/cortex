package config

import (
	"encoding/json"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestValidate_UpstreamProxy(t *testing.T) {
	for _, tc := range []struct {
		url  string
		mtls bool
		ok   bool
	}{
		{"http://192.0.2.1:3128", false, true},
		{"http://proxy:8080/", false, true},
		{"https://p:1", false, false},
		{"socks5://p:1", false, false},
		{"http://p", false, false},
		{"http://p:", false, false},
		{"http://u:p@p:1", false, false},
		{"http://p:1/x", false, false},
		{"http://p:1?q=1", false, false},
		{"http://p:1#f", false, false},
		{"http://p:1", true, false},
	} {
		c := &Config{Mode: ModeProxySidecar, Listener: forwardOnlyListener()}
		c.Listener.UpstreamProxy = tc.url
		if tc.mtls {
			c.MTLS = &MTLSConfig{}
		}
		err := Validate(c)
		if tc.ok && err != nil {
			t.Errorf("upstream_proxy %q (mtls %v): %v, want accepted", tc.url, tc.mtls, err)
		}
		if !tc.ok && (err == nil || !strings.Contains(err.Error(), "listener.upstream_proxy")) {
			t.Errorf("upstream_proxy %q (mtls %v): %v, want an error naming listener.upstream_proxy", tc.url, tc.mtls, err)
		}
	}
}

func TestValidate_ExtProcIdentityHeader(t *testing.T) {
	for _, tc := range []struct {
		header    string
		idHeaders []string
		ok        bool
	}{
		{"x-requester", nil, true},
		{"bad header", nil, false},
		{"x-cortex-who", nil, false},
		{"X-Cortex-Who", nil, false},
		{"x-gateway-session", []string{"x-gateway-session"}, false},
		{"X-Gateway-Session", []string{"x-gateway-session"}, false},
	} {
		c := &Config{Mode: ModeEnvoySidecar, Session: SessionConfig{IDHeaders: tc.idHeaders}}
		c.Listener.ExtProcIdentityHeader = tc.header
		err := Validate(c)
		if tc.ok && err != nil {
			t.Errorf("ext_proc_identity_header %q: %v, want accepted", tc.header, err)
		}
		if !tc.ok && (err == nil || !strings.Contains(err.Error(), "listener.ext_proc_identity_header")) {
			t.Errorf("ext_proc_identity_header %q: %v, want an error naming listener.ext_proc_identity_header", tc.header, err)
		}
	}
}

func TestValidate_OutboundOnlyWithInbound(t *testing.T) {
	c := &Config{Mode: ModeEnvoySidecar}
	c.Listener.ExtProcOutboundOnly = true
	if err := Validate(c); err != nil {
		t.Fatalf("outbound-only with no inbound plugins: %v, want accepted", err)
	}
	c.Pipeline.Inbound.Plugins = []PluginEntry{{Name: "jwt-validation"}}
	err := Validate(c)
	if err == nil || !strings.Contains(err.Error(), "listener.ext_proc_outbound_only") || !strings.Contains(err.Error(), "pipeline.inbound") {
		t.Errorf("Validate = %v, want an error naming listener.ext_proc_outbound_only and pipeline.inbound", err)
	}
}

func TestValidate_StampMaxNegative(t *testing.T) {
	c := &Config{Mode: ModeEnvoySidecar, Session: SessionConfig{StampMaxNewPerMinute: -1}}
	err := Validate(c)
	if err == nil || !strings.Contains(err.Error(), "session.stamp_max_new_per_minute") {
		t.Errorf("Validate = %v, want an error naming session.stamp_max_new_per_minute", err)
	}
	c.Session.StampMaxNewPerMinute = 5
	if err := Validate(c); err != nil {
		t.Errorf("stamp_max_new_per_minute 5: %v, want accepted", err)
	}
}

func TestSessionConfig_StampNewPerMinuteDefault(t *testing.T) {
	if got := (SessionConfig{}).StampNewPerMinute(); got != 30 {
		t.Errorf("unset: %d, want 30", got)
	}
	if got := (SessionConfig{StampMaxNewPerMinute: 5}).StampNewPerMinute(); got != 5 {
		t.Errorf("5: %d, want 5", got)
	}
}

// Laptop mode must not change: a config that sets none of the new keys renders without them.
func TestNewFieldsOmitEmpty(t *testing.T) {
	keys := []string{"upstream_proxy", "stamp_attribution", "ext_proc_outbound_only", "ext_proc_identity_header", "stamp_max_new_per_minute", "ext_proc_body_mode", "ext_proc_max_body_bytes"}
	for _, v := range []any{ListenerConfig{}, SessionConfig{}} {
		y, err := yaml.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		j, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range keys {
			if strings.Contains(string(y), k) || strings.Contains(string(j), k) {
				t.Errorf("zero %T renders %q:\nyaml: %s\njson: %s", v, k, y, j)
			}
		}
	}
}

func TestExtProcBodyMode_Values(t *testing.T) {
	for _, mode := range []string{"", "buffered", "full_duplex"} {
		c := &Config{Listener: ListenerConfig{ExtProcBodyMode: mode}}
		if err := validateEgressFields(c); err != nil {
			t.Errorf("ext_proc_body_mode %q: %v, want accepted", mode, err)
		}
	}
	c := &Config{Listener: ListenerConfig{ExtProcBodyMode: "streamed"}}
	if err := validateEgressFields(c); err == nil || !strings.Contains(err.Error(), "listener.ext_proc_body_mode") {
		t.Errorf("ext_proc_body_mode streamed: %v, want an error naming listener.ext_proc_body_mode", err)
	}
}

func TestExtProcMaxBodyBytes_NeedsFullDuplex(t *testing.T) {
	for _, tc := range []struct {
		mode string
		max  int
		ok   bool
	}{
		{"", 1 << 20, false},
		{"buffered", 1 << 20, false},
		{"full_duplex", 1 << 20, true},
		{"full_duplex", -1, false},
	} {
		c := &Config{Listener: ListenerConfig{ExtProcBodyMode: tc.mode, ExtProcMaxBodyBytes: tc.max}}
		err := validateEgressFields(c)
		if tc.ok && err != nil {
			t.Errorf("mode %q max %d: %v, want accepted", tc.mode, tc.max, err)
		}
		if !tc.ok && (err == nil || !strings.Contains(err.Error(), "listener.ext_proc_max_body_bytes")) {
			t.Errorf("mode %q max %d: %v, want an error naming listener.ext_proc_max_body_bytes", tc.mode, tc.max, err)
		}
	}
}
