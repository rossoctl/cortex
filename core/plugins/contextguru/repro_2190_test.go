package contextguru

import (
	"testing"
	"time"

	"github.com/rossoctl/context-guru/accrec"
	cgcomponents "github.com/rossoctl/context-guru/components"
	cgconfig "github.com/rossoctl/context-guru/config"
	"github.com/rossoctl/cortex/core/pipeline"
)

// Fixes cortex#2190 item 1: pingFromReport never set accountant.Ping.TTL, so a 1-hour-on-wait
// ping (KeepAliveReport.OneHour) was booked as if it asked no particular tier, and the
// accountant then judged the entry by the previous request's own markers instead of crediting
// the 1-hour tier the ping actually asked for.
func TestPingFromReportSetsOneHourTTL(t *testing.T) {
	window := time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)
	r := cgcomponents.KeepAliveReport{Session: "s1", Model: "claude-sonnet-4-5", FreshInput: 3,
		CacheRead: 48_000, Output: 1, Status: 200, Window: window, OneHour: true}
	p := accrec.PingFromReportAs(r, "api.anthropic.com", "")
	if p.TTL != time.Hour {
		t.Fatalf("TTL = %v, want 1h for a 1-hour-on-wait ping", p.TTL)
	}
}

// A plain ping (OneHour false) must leave TTL at 0 ("not known"): the accountant then judges the
// entry by the previous request's own markers, as before OneHour existed.
func TestPingFromReportLeavesTTLZeroForAPlainPing(t *testing.T) {
	window := time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)
	r := cgcomponents.KeepAliveReport{Session: "s1", Model: "claude-sonnet-4-5", FreshInput: 3,
		CacheRead: 48_000, Output: 1, Status: 200, Window: window}
	p := accrec.PingFromReportAs(r, "api.anthropic.com", "")
	if p.TTL != 0 {
		t.Fatalf("TTL = %v, want 0 (not known) for a plain ping", p.TTL)
	}
}

// Fixes cortex#2190 item 4: recordFor left keepalive.Record.TouchAlias/TouchAtMs/TouchSeq at
// their zero values, so a ping touched the keeper's Body-derived liveness-clock key instead of
// the one tool deferral actually wrote under (apply's Trace fields, carried on pctx as cgTouch by
// OnRequest). The library's own doc on Record.TouchAtMs says a host that runs apply MUST pass
// these three or the confirm is a no-op.
func TestRecordForPassesTheTouchClockFromOnRequest(t *testing.T) {
	pol := cachePolicy(cgconfig.CacheConfig{KeepAlive: true})
	pctx := finishedPctx(200, pipeline.AgentRoleMain)
	pipeline.SetState(pctx, cgTouchStateKey, &cgTouch{alias: "cg:seen:abc123", atMs: 1_700_000_000_000, seq: 7})

	r, ok := recordFor(pctx, "s1", pol, nil, logEmitter{})
	if !ok {
		t.Fatal("recordFor did not record a finished main-thread request")
	}
	if r.TouchAlias != "cg:seen:abc123" || r.TouchAtMs != 1_700_000_000_000 || r.TouchSeq != 7 {
		t.Fatalf("recordFor did not carry the touch clock: TouchAlias=%q TouchAtMs=%d TouchSeq=%d",
			r.TouchAlias, r.TouchAtMs, r.TouchSeq)
	}
}

// A request OnRequest never ran the engine on (no cgTouch state, e.g. one the pipeline skipped)
// must leave every touch field at zero, same as before this change: recordFor reads no state it
// was never given.
func TestRecordForLeavesTouchClockZeroWithNoCgTouchState(t *testing.T) {
	pol := cachePolicy(cgconfig.CacheConfig{KeepAlive: true})
	r, ok := recordFor(finishedPctx(200, pipeline.AgentRoleMain), "s1", pol, nil, logEmitter{})
	if !ok {
		t.Fatal("recordFor did not record a finished main-thread request")
	}
	if r.TouchAlias != "" || r.TouchAtMs != 0 || r.TouchSeq != 0 {
		t.Fatalf("recordFor set a touch clock with no cgTouch state: TouchAlias=%q TouchAtMs=%d TouchSeq=%d",
			r.TouchAlias, r.TouchAtMs, r.TouchSeq)
	}
}
