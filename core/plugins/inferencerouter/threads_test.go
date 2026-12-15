package inferencerouter

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/core/pipeline"
)

const (
	piUA           = "pi/1.10.0 (darwin; node/v24.3.0; arm64)"
	threadCreate   = `{"model":"m","messages":[{"role":"user","content":"hi"}],"thread":{"type":"create"}}`
	threadContinue = `{"model":"m","messages":[{"role":"user","content":"and then?"}],"thread":{"type":"continue","previous_message_id":"msg_1"}}`
	threadDropped  = `{"model":"m","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"},{"role":"user","content":"and then?"}]}`
)

func threadRequest(store pipeline.SharedStore, body string) *pipeline.Context {
	pctx := request(store, "api.anthropic.com", piUA, "s1")
	pctx.Body = []byte(body)
	return pctx
}

// A server that is not Anthropic's API reads a thread continuation as the whole conversation,
// so the router answers it with a 400 that names threads, and the client resends it in full.
func TestRouter_RefusesAThreadContinuationForAServerWithoutThreads(t *testing.T) {
	p := build(t, routerConfig(`"pi": "ete"`))
	pctx := threadRequest(newStore(t), threadContinue)
	a := run(t, p, pctx)

	if a.Type != pipeline.Reject || a.Violation == nil || a.Violation.Status != http.StatusBadRequest {
		t.Fatalf("action = %+v, want a 400 Reject", a)
	}
	var body struct {
		Type  string `json:"type"`
		Error struct{ Type, Message string }
	}
	if err := json.Unmarshal(a.Violation.Body, &body); err != nil || body.Type != "error" ||
		body.Error.Type != "invalid_request_error" || !strings.Contains(body.Error.Message, "thread") {
		t.Errorf("body = %s (%v), want an Anthropic invalid_request_error naming thread", a.Violation.Body, err)
	}
	assertRecord(t, pctx, pipeline.ActionDeny, "thread_not_kept", map[string]string{"server": "ete", "pin": "new"})
}

// The refusal pins a new session, so the full request the client sends next stays on its server.
func TestRouter_TheRefusedContinuationPinsItsSession(t *testing.T) {
	p, store := build(t, routerConfig(`"pi": "ete"`)), newStore(t)
	run(t, p, threadRequest(store, threadContinue))

	resent := threadRequest(store, threadDropped)
	if a := run(t, p, resent); a.Type != pipeline.Continue {
		t.Fatalf("action = %+v, want the resend routed", a)
	}
	assertRecord(t, resent, pipeline.ActionModify, "routed", map[string]string{"server": "ete", "pin": "existing"})
}

// A thread's first request carries the whole conversation, and Anthropic's own API keeps
// threads, so both are routed as usual.
func TestRouter_RoutesThreadsThatTheServerCanServe(t *testing.T) {
	anthropic := `{"servers": {"direct": {"url": "https://api.anthropic.com", "key": "k", "main": "opus", "helper": "haiku"}},
		"agents": {"pi": "direct"}}`
	for _, tc := range []struct{ name, config, body, server string }{
		{"a thread's first request", routerConfig(`"pi": "ete"`), threadCreate, "ete"},
		{"a continuation to Anthropic's API", anthropic, threadContinue, "direct"},
	} {
		pctx := threadRequest(newStore(t), tc.body)
		if a := run(t, build(t, tc.config), pctx); a.Type != pipeline.Continue || a.Violation != nil {
			t.Errorf("%s: action = %+v, want it routed", tc.name, a)
		}
		assertRecord(t, pctx, pipeline.ActionModify, "routed", map[string]string{"server": tc.server})
	}
}
