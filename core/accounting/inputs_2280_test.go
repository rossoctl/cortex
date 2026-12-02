package accounting

import (
	"context"
	"testing"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/cortex/core/pipeline"
)

// metaFor runs one request through a host, with the host's window facts (if any) stashed on the
// pctx before the pipeline runs — the way the context-guru plugin's request hook stashes them —
// and returns the RequestMeta that RequestEnd built. metaHook sees it synchronously, before the
// record's goroutine starts.
func metaFor(t *testing.T, h *Host, w *RequestWindow) accountant.RequestMeta {
	t.Helper()
	var meta accountant.RequestMeta
	h.metaHook = func(m accountant.RequestMeta) { meta = m }
	p, err := pipeline.New([]pipeline.Plugin{&operator{fwd: forwardedBody("hi")}}, pipeline.WithAccountant(h))
	if err != nil {
		t.Fatal(err)
	}
	inf := coldUsage()
	inf.Model = "claude-sonnet-4-5"
	pctx := &pipeline.Context{Host: "api.anthropic.com", Path: "/v1/messages", Method: "POST",
		Body: clientBody("hi"), SessionID: "s1"}
	pctx.Extensions.Inference = &inf
	if w != nil {
		SetRequestWindow(pctx, *w)
	}
	if act := p.Run(context.Background(), pctx); act.Type != pipeline.Continue {
		t.Fatalf("action = %v", act.Type)
	}
	return meta
}

// TestHost_RequestEndFillsWindowAndCompactionPoint: the plugin's window facts reach
// RequestMeta.Window and CompactionPoint, under the clamp rule RequestWindow.meta applies
// (cortex#2280 item 3).
func TestHost_RequestEndFillsWindowAndCompactionPoint(t *testing.T) {
	h := newHost(t)
	meta := metaFor(t, h, &RequestWindow{Window: 200000, Exact: true, CompactionPoint: 180000})
	if meta.Window != 200000 {
		t.Errorf("RequestMeta.Window = %d, want 200000 (exact window kept)", meta.Window)
	}
	if meta.CompactionPoint != 180000 {
		t.Errorf("RequestMeta.CompactionPoint = %d, want 180000", meta.CompactionPoint)
	}
}

// TestHost_RequestEndDropsInexactWindow: an inexact window is a family guess, so it is not handed
// to the library (the library declines every fraction trigger on it anyway). The point is dropped
// with it: the plugin's own compactionPointFor already collapsed the client's point and a
// guessed-window fraction into one int, with no flag here to tell them apart, so a guessed window
// must not come back as a hard cap (must-fix review; base sent 0 in every case).
func TestHost_RequestEndDropsInexactWindow(t *testing.T) {
	h := newHost(t)
	meta := metaFor(t, h, &RequestWindow{Window: 200000, Exact: false, CompactionPoint: 50000})
	if meta.Window != 0 {
		t.Errorf("RequestMeta.Window = %d, want 0 (an inexact window is dropped)", meta.Window)
	}
	if meta.CompactionPoint != 0 {
		t.Errorf("RequestMeta.CompactionPoint = %d, want 0 (an inexact window drops the point too)", meta.CompactionPoint)
	}
}

// TestHost_RequestEndClampsCompactionPoint: a compaction point at or past a known window drops to
// 0 (the window is the lower bound the library already applies), and a negative point never goes
// below 0.
func TestHost_RequestEndClampsCompactionPoint(t *testing.T) {
	h := newHost(t)
	atWindow := metaFor(t, h, &RequestWindow{Window: 100000, Exact: true, CompactionPoint: 100000})
	if atWindow.Window != 100000 || atWindow.CompactionPoint != 0 {
		t.Errorf("point at the window: Window=%d CompactionPoint=%d, want 100000 and 0",
			atWindow.Window, atWindow.CompactionPoint)
	}
	negative := metaFor(t, h, &RequestWindow{Window: 100000, Exact: true, CompactionPoint: -5})
	if negative.CompactionPoint != 0 {
		t.Errorf("negative point: CompactionPoint = %d, want 0", negative.CompactionPoint)
	}
}

// TestHost_RequestEndWithoutWindowFacts: a request no host set the facts on (a request not routed
// through the context-guru plugin) leaves both at 0, and RequestEnd does not error.
func TestHost_RequestEndWithoutWindowFacts(t *testing.T) {
	h := newHost(t)
	meta := metaFor(t, h, nil)
	if meta.Window != 0 || meta.CompactionPoint != 0 {
		t.Errorf("no window facts: Window=%d CompactionPoint=%d, want 0 and 0", meta.Window, meta.CompactionPoint)
	}
}

// TestRequestWindow_MetaRule pins the clamp rule in one place, independent of the pipeline.
func TestRequestWindow_MetaRule(t *testing.T) {
	cases := []struct {
		name      string
		in        RequestWindow
		win, comp int
	}{
		{"exact window and point", RequestWindow{Window: 200000, Exact: true, CompactionPoint: 180000}, 200000, 180000},
		{"inexact window drops the point too", RequestWindow{Window: 200000, Exact: false, CompactionPoint: 180000}, 0, 0},
		{"zero window drops the point too", RequestWindow{Window: 0, Exact: true, CompactionPoint: 7}, 0, 0},
		{"point at the window", RequestWindow{Window: 100000, Exact: true, CompactionPoint: 100000}, 100000, 0},
		{"point past the window", RequestWindow{Window: 100000, Exact: true, CompactionPoint: 120000}, 100000, 0},
		{"negative point", RequestWindow{Window: 100000, Exact: true, CompactionPoint: -5}, 100000, 0},
		{"nothing", RequestWindow{}, 0, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			win, comp := c.in.meta()
			if win != c.win || comp != c.comp {
				t.Errorf("meta() = (%d, %d), want (%d, %d)", win, comp, c.win, c.comp)
			}
		})
	}
}

// TestHost_ComputeStashesRequestRatio: a priced request's ratio is stashed on pctx for the host to
// keep for the thread's next turn (cortex#2280 item 5). The stashed tokens and bytes are
// accountant.Result.Ratio.Text().
func TestHost_ComputeStashesRequestRatio(t *testing.T) {
	h := newHost(t)
	pctx := request(t, h, "s1", "/v1/messages", clientBody("hi"),
		&operator{fwd: forwardedBody("hi")}, 200, coldUsage())
	res, ok := h.Compute(pctx)
	if !ok {
		t.Fatal("Compute returned no Result")
	}
	if res.Ratio == nil {
		t.Fatal("precondition: this request should price with a ratio in range")
	}
	wantTok, wantBytes := res.Ratio.Text()
	got, ok := RequestRatioOf(pctx)
	if !ok {
		t.Fatal("RequestRatioOf: no ratio stashed for a priced request")
	}
	if got.Tokens != wantTok || got.Bytes != wantBytes {
		t.Errorf("stashed ratio = (%d, %d), want (%d, %d) from Result.Ratio.Text()",
			got.Tokens, got.Bytes, wantTok, wantBytes)
	}
}

// TestHost_ComputeStashesNoRatioForUnpricedRequest: a request the accountant books no figure for
// (a failed status) stashes no ratio, so the host keeps the thread's last ratio rather than
// overwriting it with 0.
func TestHost_ComputeStashesNoRatioForUnpricedRequest(t *testing.T) {
	h := newHost(t)
	pctx := request(t, h, "s1", "/v1/messages", clientBody("hi"),
		&operator{fwd: forwardedBody("hi")}, 500, coldUsage())
	if _, ok := h.Compute(pctx); ok {
		t.Fatal("Compute priced a 500 response; want no figure")
	}
	if r, ok := RequestRatioOf(pctx); ok {
		t.Errorf("RequestRatioOf = %+v (ok), want no ratio for an unpriced request", r)
	}
}
