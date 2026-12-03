package reloader

import (
	"strings"
	"testing"

	"github.com/rossoctl/cortex/core/config"
)

// The egress-proxy and ext_proc fields are read once at startup, so a reload that changes
// only one of them must ask for a restart.
func TestReloader_RefusesNewRestartOnlyFields(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(*config.Config)
		block string
	}{
		{"upstream_proxy", func(c *config.Config) { c.Listener.UpstreamProxy = "http://p:3128" }, "listener"},
		{"stamp_attribution", func(c *config.Config) { c.Listener.StampAttribution = true }, "listener"},
		{"ext_proc_outbound_only", func(c *config.Config) { c.Listener.ExtProcOutboundOnly = true }, "listener"},
		{"ext_proc_identity_header", func(c *config.Config) { c.Listener.ExtProcIdentityHeader = "x-requester" }, "listener"},
		{"ext_proc_body_mode", func(c *config.Config) { c.Listener.ExtProcBodyMode = "full_duplex" }, "listener"},
		{"ext_proc_max_body_bytes", func(c *config.Config) { c.Listener.ExtProcMaxBodyBytes = 1 << 20 }, "listener"},
		{"stamp_max_new_per_minute", func(c *config.Config) { c.Session.StampMaxNewPerMinute = 5 }, "session"},
	} {
		active := &config.Config{Mode: "envoy-sidecar"}
		next := &config.Config{Mode: "envoy-sidecar"}
		tc.edit(next)
		err := validateReloadable(active, next)
		if err == nil || !strings.Contains(err.Error(), tc.block) {
			t.Errorf("%s: validateReloadable = %v, want a refusal naming %s", tc.name, err, tc.block)
		}
	}
}
