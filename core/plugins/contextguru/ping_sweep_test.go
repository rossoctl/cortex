package contextguru

import (
	"context"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accrec"
	cgcomponents "github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/cost/event"
	"github.com/rossoctl/cortex/core/pipeline"
)

// sweepReport is a keep-alive whose keeper's plain read was replaced by a sweep question
// (context-guru#1844): a 50,000-token read, with the answer's own 600 fresh input and 300
// output tokens split out, costing (by the keeper's own estimate) $0.01 beyond a plain ping.
func sweepReport(session, route string) cgcomponents.KeepAliveReport {
	return cgcomponents.KeepAliveReport{
		Session: session, Model: "claude-sonnet-5", Route: route, Status: 200,
		TS: time.Now().UnixMilli(), Window: time.Now().Add(-4 * time.Minute),
		CacheRead: 50_000, FreshInput: 600, Output: 300,
		SweepAnswerUSD: 0.01, SweepAnswer: cgcomponents.SweepAnswerTokens{FreshInput: 600, Output: 300},
	}
}

// TestPingEmitter_SplitsASweepQuestion: a keep-alive report that carried a sweep question
// (cortex#2618, context-guru#1844) reaches the cost recorder as TWO events -- the reduced ping
// and the sweep's own spend, operator accrec.SweepOperator -- never as one ping booked for the
// whole call.
func TestPingEmitter_SplitsASweepQuestion(t *testing.T) {
	rec := &costRecorder{}
	p := New()
	p.SetAccounting(acctHost(t, rec))
	pctx := finishedPctx(200, pipeline.AgentRoleMain)
	pctx.Host = "api.anthropic.com"
	em := p.pingEmitter(pctx, "s1").(cgcomponents.KeepAliveEmitter)

	em.KeepAlivePing(sweepReport("s1", "api.anthropic.com"))

	evs := rec.events()
	if len(evs) != 2 {
		t.Fatalf("recorder got %d events, want 2 (the ping and the sweep)", len(evs))
	}
	var sawPing, sawSweep bool
	for _, e := range evs {
		r, ok := event.Record(e)
		if !ok {
			t.Fatalf("event %+v has no cost record", e)
		}
		switch r.Purpose {
		case accounting.PingPurpose:
			sawPing = true
		case event.PurposeDetachedSpend:
			sawSweep = true
			if len(r.Spends) != 1 || r.Spends[0].Operator != string(accrec.SweepOperator) {
				t.Errorf("sweep spends = %+v, want one record on %q", r.Spends, accrec.SweepOperator)
			}
		default:
			t.Errorf("event Purpose = %q", r.Purpose)
		}
	}
	if !sawPing || !sawSweep {
		t.Fatalf("saw ping=%v sweep=%v, want both", sawPing, sawSweep)
	}

	// A plain ping (no sweep answer) still books exactly one event, as before this split
	// existed.
	rec2 := &costRecorder{}
	p2 := New()
	p2.SetAccounting(acctHost(t, rec2))
	pctx2 := finishedPctx(200, pipeline.AgentRoleMain)
	pctx2.Host = "api.anthropic.com"
	em2 := p2.pingEmitter(pctx2, "s1").(cgcomponents.KeepAliveEmitter)
	em2.KeepAlivePing(cgcomponents.KeepAliveReport{Session: "s1", Model: "claude-sonnet-5",
		CacheRead: 48_000, Output: 1, Status: 200, TS: time.Now().UnixMilli(), Window: time.Now().Add(-5 * time.Minute)})
	if evs2 := rec2.events(); len(evs2) != 1 {
		t.Fatalf("plain ping recorded %d events, want 1", len(evs2))
	}
}

// TestPing_BothHostsAgreeOnTheSweepSplit: the same sweep_question report, run through
// context-guru's own accrec.PingSavings and through Cortex's accounting.Host.Ping, gives the
// same Result.Ops -- same operators, same per-op usage -- both hosts booking the one split
// context-guru#1844 asks for.
func TestPing_BothHostsAgreeOnTheSweepSplit(t *testing.T) {
	h := acctHost(t)
	// A ping's billing mode is its thread's last request's (design §5.7); PingSavings always
	// prices at BillingAPI, so Host.Ping must resolve the same mode to be comparable. Prime it
	// with a real, API-key-credentialed request on the same session/thread first, the way a
	// keep-alive ping always follows a real request in production.
	pctx := finishedPctx(200, pipeline.AgentRoleMain)
	pctx.Host = "h"
	pctx.Headers.Set("X-Api-Key", "sk-ant-api03-test")
	pipe, err := pipeline.New(nil, pipeline.WithAccountant(h))
	if err != nil {
		t.Fatal(err)
	}
	if act := pipe.Run(context.Background(), pctx); act.Type != pipeline.Continue {
		t.Fatalf("priming request action = %v", act.Type)
	}
	if _, ok := h.Compute(pctx); !ok {
		t.Fatal("the priming request was refused")
	}

	r := sweepReport(pctx.SessionID, "h")
	wantRes, wantOK := accrec.PingSavings(r, nil, accrec.PingCalls{})
	if !wantOK {
		t.Fatal("context-guru's own PingSavings refused the report")
	}

	thread := accounting.ThreadOf(pctx).ID
	whole := accrec.PingFromReportAs(r, r.Route, thread)
	ping, sweep := accrec.KeepAliveEntriesAs(r, r.Route, thread)
	info := accounting.PingInfo{Status: r.Status, Duration: time.Duration(r.DurationMs) * time.Millisecond}
	if sweep != nil {
		info.Whole, info.Extra = &whole, []accountant.Operation{*sweep}
	}
	gotRes, gotOK := h.Ping(pctx.SessionID, nil, r.Route, ping, info)
	if !gotOK {
		t.Fatal("Cortex's Host.Ping refused the report")
	}

	if len(gotRes.Ops) != len(wantRes.Ops) {
		t.Fatalf("Cortex booked %d ops, context-guru %d: %+v / %+v", len(gotRes.Ops), len(wantRes.Ops), gotRes.Ops, wantRes.Ops)
	}
	for i := range wantRes.Ops {
		g, w := gotRes.Ops[i], wantRes.Ops[i]
		if g.Operator != w.Operator || g.Kind != w.Kind {
			t.Errorf("op %d: Cortex operator/kind = %q/%v, context-guru %q/%v", i, g.Operator, g.Kind, w.Operator, w.Kind)
		}
		if g.Call == nil || w.Call == nil {
			t.Fatalf("op %d: call = %+v / %+v, want both set", i, g.Call, w.Call)
		}
		if g.Call.Usage != w.Call.Usage {
			t.Errorf("op %d: Cortex usage = %+v, context-guru %+v", i, g.Call.Usage, w.Call.Usage)
		}
	}
}
