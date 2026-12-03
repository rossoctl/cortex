package main

import (
	"bytes"
	"encoding/json"
	"go/parser"
	"go/token"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/listener/extproc"
)

// captureWarns runs fn with a logger recording WARN records as JSON lines.
func captureWarns(t *testing.T, fn func(*slog.Logger)) []map[string]any {
	t.Helper()
	var buf bytes.Buffer
	fn(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimRight(buf.String(), "\n"), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decode log line %q: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

// A cost_ledger block in this binary's config is loaded, validated, and discarded:
// cortex-envoy builds a session store and stops there, with no ledger and no
// usage aggregator, so nothing in the block can take effect. Inert is the right
// answer for an ext_proc sidecar (per-pod day files are the wrong sink for spend),
// but inert-and-unmentioned is not — an operator who set dir and retention_days had
// no way to learn that from anything other than reading main.go.
func TestWarnCostLedgerInert_SaysSoWhenTheBlockIsPresent(t *testing.T) {
	on := true
	recs := captureWarns(t, func(l *slog.Logger) {
		warnCostLedgerInert(&config.Config{
			Mode:       config.ModeEnvoySidecar,
			CostLedger: &config.CostLedgerConfig{Enabled: &on, Dir: "/var/lib/cortex/cost", RetentionDays: 8},
		}, l)
	})
	if len(recs) != 1 {
		t.Fatalf("expected exactly 1 warn, got %d: %#v", len(recs), recs)
	}
	msg, _ := recs[0]["msg"].(string)
	// The key as it is spelled in YAML, so a log search for the setting finds it.
	if !strings.Contains(msg, "cost_ledger") {
		t.Errorf("warn must name the key the operator wrote, got %q", msg)
	}
	// "Configured but does nothing" is the whole point of the line; a message that
	// only said "cost ledger disabled" would read as the ordinary Kubernetes default.
	if !strings.Contains(msg, "INERT") {
		t.Errorf("warn must say the block is inert, not merely off, got %q", msg)
	}
	// And it has to say what to do, since the operator's intent (durable cost
	// history) is achievable — just not in this binary.
	fix, _ := recs[0]["fix"].(string)
	if !strings.Contains(fix, "cortex --local") {
		t.Errorf("warn must point at the binary that honours the block, got %q", fix)
	}
}

// A block that was never set must not produce a warning: every envoy sidecar in the
// fleet runs without one, and a line on all of them would train operators to ignore
// it.
func TestWarnCostLedgerInert_SilentWhenAbsent(t *testing.T) {
	recs := captureWarns(t, func(l *slog.Logger) {
		warnCostLedgerInert(&config.Config{Mode: config.ModeEnvoySidecar}, l)
	})
	if len(recs) != 0 {
		t.Errorf("expected silence when no cost_ledger block is set, got %#v", recs)
	}
}

// The inert-by-design claim rests on this binary having nowhere to put the ledger.
// Pin that: an aggregator or ledger appearing in cortex-envoy makes the warning
// a lie, and this is the test that should fail when someone wires one.
//
// Asserted against the parsed import list rather than behaviour because there is no
// seam to observe — the absence IS the property, and main() is not decomposed. Parsed
// rather than grepped so a comment mentioning either package cannot trip it.
func TestCostLedgerInertClaim_NoLedgerOrAggregatorIsLinkedHere(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, parser.ImportsOnly)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	// ONE list, used for both the match below and the existence check after it. A
	// match is the failure here, so zero hits is the pass — and a stale suffix
	// produces zero hits too. Deriving both from this slice is what makes the
	// existence check cover the matcher: an edit to THESE STRINGS blinds one and the
	// other, so it cannot go quietly green. Two copies of them would not. Editing the
	// match EXPRESSION below still can, which this does not claim to catch.
	costPkgs := []string{"core/cost/ledger", "core/cost/usage"}
	for _, imp := range file.Imports {
		path := strings.Trim(imp.Path.Value, `"`)
		for _, pkg := range costPkgs {
			if strings.HasSuffix(path, "/"+pkg) {
				t.Errorf("main.go imports %s, so cost_ledger may no longer be inert in this binary — "+
					"wire the block through and delete warnCostLedgerInert, or narrow its message", path)
			}
		}
	}
	for _, pkg := range costPkgs {
		if _, err := os.Stat(filepath.Join("..", "..", pkg)); err != nil {
			t.Fatalf("this guard matches on %s, which does not exist — the suffix is "+
				"stale and the check above can no longer fail: %v", pkg, err)
		}
	}
}

// listener.ext_proc_body_mode reaches the ext_proc server, and full_duplex logs the
// cap that applies: 32 MiB when ext_proc_max_body_bytes is unset.
func TestSetExtProcBodyMode(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    string
		max     int
		wantFD  bool
		wantLog float64 // 0: no log line
	}{
		{"unset", "", 0, false, 0},
		{"buffered", config.ExtProcBodyModeBuffered, 0, false, 0},
		{"full_duplex default cap", config.ExtProcBodyModeFullDuplex, 0, true, 32 << 20},
		{"full_duplex set cap", config.ExtProcBodyModeFullDuplex, 1 << 20, true, 1 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			srv := &extproc.Server{}
			setExtProcBodyMode(srv, &config.Config{Listener: config.ListenerConfig{
				ExtProcBodyMode: tc.mode, ExtProcMaxBodyBytes: tc.max,
			}}, slog.New(slog.NewJSONHandler(&buf, nil)))
			if srv.FullDuplex != tc.wantFD || srv.MaxBodyBytes != tc.max {
				t.Fatalf("FullDuplex=%v MaxBodyBytes=%d, want %v %d", srv.FullDuplex, srv.MaxBodyBytes, tc.wantFD, tc.max)
			}
			if tc.wantLog == 0 {
				if buf.Len() != 0 {
					t.Fatalf("want no log, got %s", buf.String())
				}
				return
			}
			var rec map[string]any
			if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
				t.Fatalf("want one log line, got %q: %v", buf.String(), err)
			}
			if rec["msg"] != "ext_proc: full_duplex body mode" || rec["max_body_bytes"] != tc.wantLog {
				t.Fatalf("log = %v, want max_body_bytes %v", rec, tc.wantLog)
			}
		})
	}
}
