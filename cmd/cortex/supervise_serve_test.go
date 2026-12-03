package main

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// The supervisor's child must always be `<self> serve …`.
//
// Before the commands moved to the top level, the child was os.Args[1:] minus the
// supervise flag, and a child with no arguments started the proxy. A child with no
// arguments now opens the VIEWER — so `cortex --supervise` with nothing else would
// hand launchd a TUI. The `serve` word is what keeps that a proxy.
//
// Driven through the same filtering main uses, by setting os.Args: runSupervisor
// reads it directly, and a copy of its loop here would pass with the real one deleted.
func TestSupervisorChildAlwaysServes(t *testing.T) {
	for _, tc := range []struct {
		name string
		argv []string
		want string
		why  string
	}{
		{
			name: "legacy flags only",
			argv: []string{"/x/cortex", "--supervise", "--config", "/c.yaml"},
			want: "serve --config /c.yaml",
			why:  "a unit written before this change",
		},
		{
			name: "already says serve",
			argv: []string{"/x/cortex", "serve", "--supervise", "--config", "/c.yaml"},
			want: "serve --config /c.yaml",
			why:  "serve must not be doubled",
		},
		{
			name: "supervise alone",
			argv: []string{"/x/cortex", "--supervise"},
			want: "serve",
			why:  "the case that would otherwise open a viewer under launchd",
		},
		{
			name: "short flag spelling",
			argv: []string{"/x/cortex", "-supervise", "--config", "/c.yaml"},
			want: "serve --config /c.yaml",
			why:  "the plist writes one dash",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saved := os.Args
			os.Args = tc.argv
			defer func() { os.Args = saved }()

			got := supervisorChildArgs("supervise")
			if strings.Join(got, " ") != tc.want {
				t.Errorf("child argv = %q, want %q (%s)", got, tc.want, tc.why)
			}
			if slices.Contains(got, "--supervise") || slices.Contains(got, "-supervise") {
				t.Errorf("the supervise flag survived into the child: %q", got)
			}
		})
	}
}
