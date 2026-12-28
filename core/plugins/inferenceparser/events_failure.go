package inferenceparser

import (
	events "github.com/rossoctl/accountant/events"
	"github.com/rossoctl/accountant/host/providerfacts"
	"github.com/rossoctl/cortex/core/pipeline"
)

// failureByKind maps each EventError.Kind that a Cortex listener reports (pipeline.Context.SetFailure)
// to the accountant's generic failure class. events.ErrorKind then gives resp.error_kind from it
// (accountant docs/events/events.md §10.1). This is the one Cortex-side table; the rule from a
// failure and a status to resp.error_kind is the accountant's.
//
// A kind with no generic class goes to the closest generic value, or to failureOther. FailureNone
// is only for a forwarded request whose status the upstream gave: events.ErrorKind reads a status of
// 400 or more with FailureNone as upstream_error (accountant cortex-wiring.md W6.9, events.md §10.1
// rule 4). So a status that Cortex writes itself never maps to FailureNone. Each row says why.
//
// WHAT REACHES THE EVENT TODAY. The accountant.request event is owed only after inference-parser's
// response pass has run (accountant(), from settleCost). So only failures raised after that pass
// reach resp.error_kind: a stream that broke (proxy_error for the idle cutoff or the frame cap,
// upstream_* and client_canceled mid-stream), a WebSocket turn (turn_interrupted, backend_error),
// and the status-derived kinds (FailureNone with the upstream's status). The rows marked
// "NOT YET EMITTED" are pre-response or tunnel-only: the request gets no event at all yet, so they
// never show up in the data. They are kept so the table is complete when rossoctl/cortex#2599
// gives a failed request its event.
var failureByKind = map[string]events.Failure{
	// The transport kinds of pipeline.TransportError and pipeline.ExchangeFailure. They have the
	// same spelling as the accountant's values. Emitted for a stream that broke after the response
	// began. Before the response (a failed client.Do), NOT YET EMITTED (#2599).
	"upstream_timeout": events.FailureUpstreamTimeout,
	"upstream_refused": events.FailureUpstreamRefused,
	"upstream_dns":     events.FailureUpstreamDNS,
	"upstream_tls":     events.FailureUpstreamTLS,
	"upstream_error":   events.FailureUpstream,
	"client_canceled":  events.FailureClientCanceled,
	// Cortex's own cuts: a stream idle over the read cutoff and a frame over the cap are emitted. A
	// buffered body over the limit (forwardproxy bufferResponseBody, ext_proc over-cap) and a broken
	// WebSocket relay after the 101 are NOT YET EMITTED (#2599).
	"proxy_error": events.FailureProxy,
	// bodyread: the client's request body could not be read. Cortex failed the request at its own
	// read, as for proxy_error. Pre-response: NOT YET EMITTED (#2599).
	"request_unreadable": events.FailureProxy,
	// The upstream answered with an error status (a WebSocket turn's error event). The upstream gave
	// the status, so FailureNone is right: 429 is rate_limited, 529 overloaded, other 4xx/5xx
	// upstream_error.
	"backend_error": events.FailureNone,
	// A guardrail block and a plugin's refusal (pipeline.DeriveError, sessionevent.Deny). Rows for
	// completeness: these kinds do not reach SetFailure today, and a request-phase deny has no event
	// (#2599).
	"blocked": events.FailureDenied,
	"policy":  events.FailureDenied,

	// pipeline.ErrorKind* (model/session.go).
	//
	// upgrade_declined: Cortex writes the 426 itself, so the client uses HTTPS. It is not an
	// upstream error, not a failure of Cortex (proxy_error), and not a gate's refusal (denied): the
	// client is told to retry another way. No generic class fits, so it is "other". Pre-response:
	// NOT YET EMITTED (#2599).
	pipeline.ErrorKindUpgradeDeclined: failureOther,
	// turn_interrupted: the client closed the WebSocket before the turn ended (Codex's Esc). That is
	// client_canceled: "the client left before the response ended".
	pipeline.ErrorKindTurnInterrupted: events.FailureClientCanceled,
	// destination_private: the egress guard refused the destination, and the request did not go
	// upstream. A gate of the host refused it. Pre-response: NOT YET EMITTED (#2599).
	pipeline.ErrorKindDestinationPrivate: events.FailureDenied,
	// gateway_unavailable: the praxis hop answers 503 because cortex-gateway, its upstream, is not
	// ready or refuses the dial. Either cause is an upstream failure. Pre-response: NOT YET EMITTED
	// (#2599).
	pipeline.ErrorKindGatewayUnavailable: events.FailureUpstream,
	// upstream_unverified: the origin's certificate did not verify (tls_bridge.fail_closed).
	// Tunnel-only: NOT YET EMITTED (#2599).
	pipeline.ErrorKindUpstreamUnverified: events.FailureUpstreamTLS,
	// misdirected_request: a 421 for a request that names a host other than its tunnel's. Cortex
	// refuses it, and it does not go upstream. Pre-response: NOT YET EMITTED (#2599).
	pipeline.ErrorKindMisdirectedRequest: events.FailureDenied,
	// not_tls: under tls_bridge.fail_closed, Cortex closes a connection whose first bytes are not a
	// TLS handshake. A refusal, and nothing goes upstream. Tunnel-only: NOT YET EMITTED (#2599).
	pipeline.ErrorKindNotTLS: events.FailureDenied,
	// The two tunnel close kinds. A tunnel has no request event (NOT YET EMITTED, #2599); they are
	// here so the table is complete. tls_handshake is the client's handshake with Cortex's bridge, so the failure is on
	// Cortex's side. dial_failed lost its Go error, so it gets the general upstream class.
	"tls_handshake": events.FailureProxy,
	"dial_failed":   events.FailureUpstream,
}

// failureOf is the generic failure class of pctx's request, for events.ResponseInput.Failure:
//
//  1. A request the pipeline denied (pctx.Outcome FinalAction deny) is FailureDenied. The gate is
//     the plugins entry with action deny (events.md §6.9.4). Only a response-phase deny reaches the
//     event today; a request-phase deny has none yet (#2599).
//  2. Else the listener's explicit failure (pctx.Failure), through failureByKind.
//  3. A kind that is not in the table is failureOther. It is not passed through: a plugin's
//     Violation.Code can be the kind (forwardproxy's response-binding refusal), and a code that
//     happens to be an accountant value, such as rate_limited, must not become that kind.
//  4. No explicit failure on a request that was not forwarded, with an error status, is
//     failureOther: Cortex wrote that status itself, so it is not upstream_error.
//  5. Else FailureNone: the upstream's status decides (429 rate_limited, 529 overloaded, other
//     4xx/5xx upstream_error, else absent).
func failureOf(pctx *pipeline.Context) events.Failure {
	if o := pctx.Outcome(); o != nil && o.FinalAction == pipeline.OutcomeDeny {
		return events.FailureDenied
	}
	fail := pctx.Failure()
	if fail != nil && fail.Kind != "" {
		if f, ok := failureByKind[fail.Kind]; ok {
			return f
		}
		return failureOther
	}
	if pctx.UpstreamSentAt.IsZero() && pctx.StatusCode >= 400 {
		return failureOther
	}
	return events.FailureNone
}

// failureOther is resp.error_kind "other" (events.md §6.6): a failure with no generic class. The
// accountant has no constant for it; a value outside its list is sent as "other" (E1), and this is
// that value spelled out.
const failureOther events.Failure = "other"

// providerErrorFacts is resp.error.* (events.md §6.6.2) for an upstream 4xx: the provider's error
// type, a fixed class and the numbers of the message, read from the error body by the accountant's
// classifier. It never keeps the message text. nil when the classifier found neither a type nor a
// class. A 0 number means the message did not state it, so it stays absent.
func providerErrorFacts(status int, body []byte) *events.ErrorClassFacts {
	pe := providerfacts.ClassifyProviderError(status, body)
	if pe.Type == "" && pe.Class == "" {
		return nil
	}
	return &events.ErrorClassFacts{
		ProviderType: pe.Type,
		Class:        pe.Class,
		PromptTokens: positive(pe.PromptTokens),
		MaxTokens:    positive(pe.MaxTokens),
		LimitTokens:  positive(pe.Limit),
	}
}

// positive is a pointer to n as an int, or nil when n is 0 (not stated).
func positive(n int64) *int {
	if n <= 0 {
		return nil
	}
	v := int(n)
	return &v
}
