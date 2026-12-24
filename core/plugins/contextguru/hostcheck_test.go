package contextguru

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/rossoctl/context-guru/apply"
	cgcomponents "github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/dispatch"
	"github.com/rossoctl/context-guru/lifecycle"
	cgstore "github.com/rossoctl/context-guru/store"
	"github.com/rossoctl/cortex/core/pipeline"
)

// allowedUnset is this plugin's explicit allow-list: a Required field (apply.Opts.Check,
// lifecycle.Pre.Check, lifecycle.Fin.Check, keepalive.Options.Check, keepalive.Record.Check) this
// plugin leaves unset on purpose, with the reason it is safe here. checkAllowing fails on any
// Required field reported unset that is not listed here (rossoctl/cortex#2323, context-guru#1616
// layer 3).
//
// Empty today: every Required field apply.Opts, lifecycle.Pre, lifecycle.Fin, keepalive.Options
// and keepalive.Record classify is wired (cortex#2277, #2280). Add an entry here, with a reason,
// only when a field is left unset on purpose — never to silence a newly-unwired one.
var allowedUnset = map[string]string{}

// checkAllowing fails t for every line in got ("<Field> unset: <effect>", hostcheck.Check's
// format) whose field is not in allowedUnset.
func checkAllowing(t *testing.T, label string, got []string) {
	t.Helper()
	for _, line := range got {
		field, _, _ := strings.Cut(line, " unset:")
		if _, ok := allowedUnset[field]; ok {
			continue
		}
		t.Errorf("%s.Check(): %s (not in allowedUnset)", label, line)
	}
}

// TestApplyOptsPassesHostCheck builds the plugin's real apply.Opts — the literal OnRequest sends
// to apply.BodyOpts, captured through the applyBodyOpts seam rather than a hand-copy of its field
// list — and asserts apply.Opts.Check() reports nothing outside allowedUnset. This is the
// conformance test context-guru#1616 layer 3 and cortex#2323 ask for: a context-guru bump that
// adds a new Required field now fails this test instead of degrading silently, the way the 6 gaps
// in cortex#2280 and the 7 in context-guru#1616 went unnoticed for weeks.
func TestApplyOptsPassesHostCheck(t *testing.T) {
	// cache.strategy makes oneHourFirstFor return a non-nil closure (Required: OneHourFirst);
	// the x-api-key header below makes anthropicIncoming find a credential (Required: Models).
	p := configured(t, `{"engine":{"pipeline":["collapse"],"components":{"collapse":{"max_tokens":10,"head_lines":2,"tail_lines":2}},"cache":{"strategy":"1-hour-always"}}}`)

	var called bool
	var got apply.Opts
	orig := applyBodyOpts
	applyBodyOpts = func(ctx context.Context, pipe *cgcomponents.Pipeline, st cgstore.Store, o apply.Opts) apply.Result {
		called, got = true, o
		return orig(ctx, pipe, st, o)
	}
	t.Cleanup(func() { applyBodyOpts = orig })

	headers := http.Header{}
	headers.Set("x-api-key", "test-key")
	pctx := &pipeline.Context{
		Direction: pipeline.Outbound, Method: "POST", Scheme: "https",
		Host: "api.anthropic.com", Path: "/v1/messages", Headers: headers,
		Body:    cachedAnthropicBody(t, 1),
		Session: &pipeline.SessionView{ID: "s2323"}, SessionID: "s2323",
	}
	invokeReq(p, pctx)

	if !called {
		t.Fatal("applyBodyOpts was never called; the request did not reach the engine")
	}
	checkAllowing(t, "apply.Opts", got.Check())
}

// TestLifecyclePrePassesHostCheck builds the plugin's real lifecycle.Pre — the literal OnRequest
// sends to lifecycle.Prepare since context-guru#2503's Pre/Prepare split, captured through the
// lifecyclePrepare seam rather than a hand-copy of its field list — and asserts
// lifecycle.Pre.Check() reports nothing outside allowedUnset. apply.Opts is still built inside
// Pre.Apply (TestApplyOptsPassesHostCheck above checks it there); this test covers the Pre fields
// Prepare itself reads unconditionally (Pipe, Store, Orig, Apply, Arrive, Account).
func TestLifecyclePrePassesHostCheck(t *testing.T) {
	p := configured(t, `{"engine":{"pipeline":["collapse"],"components":{"collapse":{"max_tokens":10,"head_lines":2,"tail_lines":2}},"cache":{"strategy":"1-hour-always"}}}`)

	var called bool
	var got lifecycle.Pre
	orig := lifecyclePrepare
	lifecyclePrepare = func(pre lifecycle.Pre) *lifecycle.Prepared {
		called, got = true, pre
		return orig(pre)
	}
	t.Cleanup(func() { lifecyclePrepare = orig })

	headers := http.Header{}
	headers.Set("x-api-key", "test-key")
	pctx := &pipeline.Context{
		Direction: pipeline.Outbound, Method: "POST", Scheme: "https",
		Host: "api.anthropic.com", Path: "/v1/messages", Headers: headers,
		Body:    cachedAnthropicBody(t, 1),
		Session: &pipeline.SessionView{ID: "s2323pre"}, SessionID: "s2323pre",
	}
	invokeReq(p, pctx)

	if !called {
		t.Fatal("lifecyclePrepare was never called; the request did not reach OnRequest's Prepare call")
	}
	checkAllowing(t, "lifecycle.Pre", got.Check())
}

// TestKeepaliveOptionsPassesHostCheck builds the plugin's real keepalive.Options the same way
// Configure does (p.keepaliveOptions, pulled out of Configure for exactly this test) and asserts
// keepalive.Options.Check() reports nothing outside allowedUnset.
func TestKeepaliveOptionsPassesHostCheck(t *testing.T) {
	p := configured(t, collapseEngine)
	if p.disp == nil || p.waits == nil {
		t.Fatal("precondition: keep-alive is on by default (TestKeepAliveOnByDefaultWithANonEmptyEngine); p.disp/p.waits should be set")
	}
	checkAllowing(t, "keepalive.Options", p.keepaliveOptions().Check())
}

// TestKeepaliveRecordPassesHostCheck builds the plugin's real keepalive.Record through
// recordAndStore — recordKeepAlive's own two steps (recordFor, then the write-through Store
// assignment, context-guru#1597), pulled into one function for exactly this test — and asserts
// keepalive.Record.Check() reports nothing outside allowedUnset.
func TestKeepaliveRecordPassesHostCheck(t *testing.T) {
	p := configured(t, collapseEngine)
	r, ok := p.recordAndStore(finishedPctx(200, pipeline.AgentRoleMain), "s1",
		func() dispatch.Ref { return "" }, logEmitter{})
	if !ok {
		t.Fatal("recordAndStore declined a finished main-thread request; want a Record to check")
	}
	checkAllowing(t, "keepalive.Record", r.Check())
}

// TestLifecycleFinPassesHostCheck builds the plugin's real lifecycle.Fin — the literal
// finishEngine sends to lifecycle.Finish, captured through the lifecycleFinish seam rather than a
// hand-copy of its field list — and asserts lifecycle.Fin.Check() reports nothing outside
// allowedUnset (review finding: context-guru#1616 classifies lifecycle.Fin too, alongside
// apply.Opts and keepalive.Options/Record).
func TestLifecycleFinPassesHostCheck(t *testing.T) {
	p := configured(t, `{"engine":{"pipeline":["collapse"],"components":{"collapse":{"max_tokens":10,"head_lines":2,"tail_lines":2}},"cache":{"strategy":"1-hour-always"}}}`)

	var called bool
	var got lifecycle.Fin
	orig := lifecycleFinish
	lifecycleFinish = func(f lifecycle.Fin) {
		called, got = true, f
		orig(f)
	}
	t.Cleanup(func() { lifecycleFinish = orig })

	headers := http.Header{}
	headers.Set("x-api-key", "test-key")
	pctx := &pipeline.Context{
		Direction: pipeline.Outbound, Method: "POST", Scheme: "https",
		Host: "api.anthropic.com", Path: "/v1/messages", Headers: headers,
		Body:    cachedAnthropicBody(t, 1),
		Session: &pipeline.SessionView{ID: "s2323fin"}, SessionID: "s2323fin",
	}
	invokeReq(p, pctx)
	pctx.StatusCode = http.StatusOK
	p.OnFinish(context.Background(), pctx)

	if !called {
		t.Fatal("lifecycleFinish was never called; the request did not reach finishEngine's lifecycle.Finish call")
	}
	checkAllowing(t, "lifecycle.Fin", got.Check())
}
