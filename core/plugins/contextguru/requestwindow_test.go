package contextguru

import (
	"context"
	"net/http"
	"testing"

	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/compactionpoint"
	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/pipeline"
)

// requestWindowFor hands the accountant the numbers of the library's accrec.ClientLimits. These cases
// are the ones core/accounting's RequestWindow.meta used to pin, now stated as the client's Point.
// An inexact window drops a fractional point and the window (a guess is a guess), and a point at or
// past the window drops to 0.
func TestRequestWindowFor(t *testing.T) {
	abs := func(n int) compactionpoint.Point { return compactionpoint.Point{Abs: n} }
	frac := func(f float64) compactionpoint.Point { return compactionpoint.Point{Frac: f} }
	cases := []struct {
		name      string
		window    int
		exact     bool
		point     compactionpoint.Point
		win, comp int
	}{
		{"exact window and absolute point", 200000, true, abs(180000), 200000, 180000},
		{"exact window and fractional point", 200000, true, frac(0.9), 200000, 180000},
		{"inexact window drops a fractional point too", 200000, false, frac(0.9), 0, 0},
		{"point at the window", 100000, true, abs(100000), 100000, 0},
		{"point past the window", 100000, true, abs(120000), 100000, 0},
		{"fraction of 1.0 is the window", 100000, true, frac(1), 100000, 0},
		{"no window, fractional point", 0, true, frac(0.9), 0, 0},
		{"nothing", 0, false, compactionpoint.Point{}, 0, 0},
		// The library keeps an absolute point on an inexact window: the client's own number does not
		// depend on our guess. The old copy in core/accounting dropped it (it could not tell the two
		// kinds of point apart).
		{"inexact window keeps an absolute point", 200000, false, abs(50000), 0, 50000},
		// The built-in assumed point of Claude Code on a native-1M model: absolute, so it passes on a
		// guessed window (Window stays 0). This is the common case of the change.
		{"inexact window, claude_assumed point", 1_000_000, false,
			compactionpoint.Point{Abs: 367_000, Source: compactionpoint.ClaudeAssumed}, 0, 367_000},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := requestWindowFor(c.window, c.exact, c.point)
			if got.Window != c.win || got.CompactionPoint != c.comp {
				t.Errorf("requestWindowFor = (%d, %d), want (%d, %d)", got.Window, got.CompactionPoint, c.win, c.comp)
			}
			w, cp := accrec.ClientLimits(c.window, c.exact, c.point)
			if got.Window != w || got.CompactionPoint != cp {
				t.Errorf("requestWindowFor = (%d, %d), accrec.ClientLimits = (%d, %d): must be the library's answer",
					got.Window, got.CompactionPoint, w, cp)
			}
		})
	}
}

// OnRequest stashes, for the accountant's RequestEnd, the library's answer for the request's own
// window and client point: the operator's exact window is passed, the built-in table's guess is not.
func TestOnRequestStashesTheLibrarysWindowFacts(t *testing.T) {
	for _, c := range []struct {
		name, cfg string
		wantWin   bool
	}{
		{"exact operator window", `{` + offline + `, "windows": {"claude-sonnet-5": 1000000}}}`, true},
		{"built-in guess", `{` + offline + `}}`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := configured(t, c.cfg)
			pctx := anthropicPctx("api.anthropic.com", pipeline.AgentRoleMain)
			window, exact := p.windowFor(context.Background(), pctx)
			_, _, point := p.compactionPointFor(context.Background(), pctx, window)
			want := requestWindowFor(window, exact, point)
			if (want.Window != 0) != c.wantWin {
				t.Fatalf("setup: window handed on = %d, want one: %v", want.Window, c.wantWin)
			}

			invokeReq(p, pctx)

			got, ok := accounting.RequestWindowOf(pctx)
			if !ok {
				t.Fatal("OnRequest stashed no window facts")
			}
			if got != want {
				t.Errorf("stashed %+v, want %+v (accrec.ClientLimits of the request's window and point)", got, want)
			}
		})
	}
}

// Claude Code on a native-1M model with no operator window: the guessed window is not handed on
// (Window 0), but the client's assumed point is, as it is in the context-guru proxy. The accountant's
// baseline then compacts at 367k, not at its 1M default, so its savings figures move for this whole
// class of traffic. With a guessed window, the old copy in core/accounting sent (0, 0). An operator
// window makes the window exact, and then the old copy sent the same figures.
func TestOnRequestStashesTheAssumedPointOfClaudeCode(t *testing.T) {
	stashed := func(t *testing.T, p *ContextGuru) accounting.RequestWindow {
		t.Helper()
		pctx := modelPctx("claude-sonnet-5")
		pctx.Headers = http.Header{"User-Agent": {claudeUA}, "Anthropic-Version": {"2023-06-01"}}
		invokeReq(p, pctx)
		got, ok := accounting.RequestWindowOf(pctx)
		if !ok {
			t.Fatal("OnRequest stashed no window facts")
		}
		return got
	}

	t.Run("hosted: built-in window, assumed point", func(t *testing.T) {
		got := stashed(t, configuredInstall(t, false))
		if got != (accounting.RequestWindow{Window: 0, CompactionPoint: 367_000, ModelWindow: 1_000_000, Exact: false}) {
			t.Errorf("stashed %+v, want Window 0 and CompactionPoint 367000 (claude_assumed)", got)
		}
	})
	t.Run("local: the settings file gives the configured point", func(t *testing.T) {
		p := configuredInstall(t, true)
		p.claudeReader = hermeticReader(claudeSettingsHome(t))
		got := stashed(t, p)
		if got.Window != 0 || got.CompactionPoint < 900_000 || got.CompactionPoint == 367_000 {
			t.Errorf("stashed %+v, want Window 0 and the configured point near 967000", got)
		}
	})
	t.Run("an operator window makes the window exact: the figures are the old ones", func(t *testing.T) {
		p := configured(t, `{`+offline+`, "windows": {"claude-sonnet-5": 1000000}}}`)
		got := stashed(t, p)
		if got != (accounting.RequestWindow{Window: 1_000_000, CompactionPoint: 367_000, ModelWindow: 1_000_000, Exact: true}) {
			t.Errorf("stashed %+v, want the exact 1M window and 367000, as the old copy also sent", got)
		}
	})
}
