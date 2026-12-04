//go:build include_driver_moca

package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/core/listener/vmcontrol"
)

func TestResolveControlConfig(t *testing.T) {
	env := func(kv ...string) func(string) string {
		m := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return func(k string) string { return m[k] }
	}

	cases := []struct {
		name    string
		getenv  func(string) string
		wantErr string // "" = no error; matched as a substring
		wantOn  bool
	}{
		{
			name:   "unset socket: off, tenancy not even read",
			getenv: env(envTenancy, "multi"),
		},
		{
			name:   "single tenancy",
			getenv: env(envControlSock, "/run/c.sock", envControlUIDs, "501", envTenancy, "single", envEgressAllow, "api.github.com:443"),
			wantOn: true,
		},
		{
			name:   "tenancy unset",
			getenv: env(envControlSock, "/run/c.sock", envControlUIDs, "0", envEgressAllow, "api.github.com:443"),
			wantOn: true,
		},
		{
			name:    "multi tenancy is a boot failure naming the variable",
			getenv:  env(envControlSock, "/run/c.sock", envControlUIDs, "0", envTenancy, "multi"),
			wantErr: envTenancy,
		},
		{
			name:    "unknown tenancy value names the variable",
			getenv:  env(envControlSock, "/run/c.sock", envControlUIDs, "0", envTenancy, "dual"),
			wantErr: envTenancy,
		},
		{
			name:    "socket without uids is a misconfiguration",
			getenv:  env(envControlSock, "/run/c.sock"),
			wantErr: envControlUIDs,
		},
		{
			name:    "socket and uids without an allow list is a misconfiguration",
			getenv:  env(envControlSock, "/run/c.sock", envControlUIDs, "0"),
			wantErr: envEgressAllow,
		},
		{
			name:    "a blank allow list is a misconfiguration",
			getenv:  env(envControlSock, "/run/c.sock", envControlUIDs, "0", envEgressAllow, " , "),
			wantErr: envEgressAllow,
		},
		{
			name:    "a non-integer uid names the variable",
			getenv:  env(envControlSock, "/run/c.sock", envControlUIDs, "0,root"),
			wantErr: envControlUIDs,
		},
		{
			name:    "a negative uid is refused",
			getenv:  env(envControlSock, "/run/c.sock", envControlUIDs, "-1"),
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

	// The uid list parses comma-separated with whitespace, and the allow list
	// lands in the config.
	cc, err := resolveControlConfig(env(envControlSock, "/run/c.sock", envControlUIDs, "0, 501 ,2",
		envEgressAllow, " api.github.com:443 , b.test:80"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cc.AllowedUIDs) != 3 || cc.AllowedUIDs[0] != 0 || cc.AllowedUIDs[1] != 501 || cc.AllowedUIDs[2] != 2 {
		t.Errorf("uids = %v, want [0 501 2]", cc.AllowedUIDs)
	}
	if len(cc.EgressAllow) != 2 || cc.EgressAllow[0] != "api.github.com:443" || cc.EgressAllow[1] != "b.test:80" {
		t.Errorf("egress allow = %v, want [api.github.com:443 b.test:80]", cc.EgressAllow)
	}
}

// With no socket, MOCA_EGRESS_ALLOW is ignored, and the log says so. With the
// socket, the list is read and there is no warning.
func TestResolveControlConfigWarnsOnIgnoredAllow(t *testing.T) {
	var buf bytes.Buffer
	restore := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(restore) })

	cc, err := resolveControlConfig(func(k string) string {
		return map[string]string{envEgressAllow: "a.test:443"}[k]
	})
	if err != nil || cc.Socket != "" || cc.EgressAllow != nil {
		t.Fatalf("no socket: got %+v, %v; want the channel off and no list", cc, err)
	}
	if !strings.Contains(buf.String(), envEgressAllow+" is set") {
		t.Fatalf("no socket: no warning that %s is ignored; log: %q", envEgressAllow, buf.String())
	}

	buf.Reset()
	cc, err = resolveControlConfig(func(k string) string {
		return map[string]string{envControlSock: "/run/c.sock", envControlUIDs: "0", envEgressAllow: "a.test:443"}[k]
	})
	if err != nil || len(cc.EgressAllow) != 1 {
		t.Fatalf("socket set: got %+v, %v; want the list read", cc, err)
	}
	if strings.Contains(buf.String(), envEgressAllow) {
		t.Fatalf("socket set: warned about %s; log: %q", envEgressAllow, buf.String())
	}
}

// The config field wins when both are set; the env list fills an empty field.
func TestEgressAllowEntries(t *testing.T) {
	cc := controlConfig{EgressAllow: []string{"env.test:443"}}
	if got := egressAllowEntries([]string{"cfg.test:443"}, cc); len(got) != 1 || got[0] != "cfg.test:443" {
		t.Errorf("both set: got %v, want the config field", got)
	}
	if got := egressAllowEntries(nil, cc); len(got) != 1 || got[0] != "env.test:443" {
		t.Errorf("empty field: got %v, want the env list", got)
	}
	if got := egressAllowEntries(nil, controlConfig{}); got != nil {
		t.Errorf("neither set: got %v, want nil", got)
	}
}

func TestResolveControlConfigLimits(t *testing.T) {
	base := map[string]string{envControlSock: "/run/c.sock", envControlUIDs: "0", envEgressAllow: "api.github.com:443"}
	resolve := func(kv ...string) (controlConfig, error) {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return resolveControlConfig(func(k string) string { return m[k] })
	}

	cc, err := resolve(envMaxConnsPerVM, "2", envMaxRequestsPerSession, " 3 ")
	if err != nil || cc.Limits.MaxConnsPerVM != 2 || cc.Limits.MaxRequestsPerSession != 3 {
		t.Fatalf("limits = %+v, %v; want 2 and 3", cc.Limits, err)
	}
	if cc, err := resolve(); err != nil || cc.Limits != (vmcontrol.Limits{}) {
		t.Errorf("unset limits = %+v, %v; want zero, for vmcontrol's defaults", cc.Limits, err)
	}
	for _, name := range []string{envMaxConnsPerVM, envMaxRequestsPerSession} {
		for _, bad := range []string{"0", "-1", "ten"} {
			if _, err := resolve(name, bad); err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("%s=%q: error %v, want one naming the variable", name, bad, err)
			}
		}
	}
}
