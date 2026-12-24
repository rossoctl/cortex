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

// TestHost_RequestEndFillsWindowAndCompactionPoint: the host's window facts reach
// RequestMeta.Window and CompactionPoint as they are (cortex#2280 item 3). RequestEnd adds no rule:
// the decision is the library's accrec.ClientLimits, called by the context-guru plugin
// (plugins/contextguru TestRequestWindowFor).
func TestHost_RequestEndFillsWindowAndCompactionPoint(t *testing.T) {
	h := newHost(t)
	meta := metaFor(t, h, &RequestWindow{Window: 200000, CompactionPoint: 180000})
	if meta.Window != 200000 {
		t.Errorf("RequestMeta.Window = %d, want 200000", meta.Window)
	}
	if meta.CompactionPoint != 180000 {
		t.Errorf("RequestMeta.CompactionPoint = %d, want 180000", meta.CompactionPoint)
	}
	// A point with no window is passed too: an absolute client point does not need the window.
	meta = metaFor(t, h, &RequestWindow{CompactionPoint: 50000})
	if meta.Window != 0 || meta.CompactionPoint != 50000 {
		t.Errorf("Window=%d CompactionPoint=%d, want 0 and 50000", meta.Window, meta.CompactionPoint)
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

// TestHost_RequestMetaPassesCheckRequestMeta: the accountant.RequestMeta RequestEnd builds —
// captured through metaHook, the same input accountant#150's Trackers.BeginRequest keys and
// orders a request by — passes accountant.CheckRequestMeta (RequestID and Session non-empty, At
// not the zero time). This is the RequestMeta half of the conformance test
// rossoctl/context-guru#1616 layer 3 and rossoctl/cortex#2323 ask for: a host construction that
// stops setting RequestID, Session or At now fails this test instead of silently mis-keying a
// request (see accountant.CheckRequestMeta's own doc for why Model is not checked).
func TestHost_RequestMetaPassesCheckRequestMeta(t *testing.T) {
	h := newHost(t)
	meta := metaFor(t, h, &RequestWindow{Window: 200000, CompactionPoint: 180000})
	if ok, reason := accountant.CheckRequestMeta(meta); !ok {
		t.Errorf("CheckRequestMeta(%+v) = false, reason %q", meta, reason)
	}
}
