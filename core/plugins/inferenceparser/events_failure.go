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
// A kind with no generic class goes to the closest generic value, or to FailureNone when the
// status alone says what happened. Each row says why.
var failureByKind = map[string]events.Failure{
	// The transport kinds of pipeline.TransportError and pipeline.ExchangeFailure. They have the
	// same spelling as the accountant's values.
	"upstream_timeout": events.FailureUpstreamTimeout,
	"upstream_refused": events.FailureUpstreamRefused,
	"upstream_dns":     events.FailureUpstreamDNS,
	"upstream_tls":     events.FailureUpstreamTLS,
	"upstream_error":   events.FailureUpstream,
	"client_canceled":  events.FailureClientCanceled,
	// Cortex's own cuts: a body over a buffer limit, a stream idle over the read cutoff, a frame
	// over the cap, a broken WebSocket relay.
	"proxy_error": events.FailureProxy,
	// bodyread: the client's request body could not be read. Cortex failed the request at its own
	// read, as for proxy_error.
	"request_unreadable": events.FailureProxy,
	// The upstream answered with an error status (a WebSocket turn's error event). That status is
	// resp.status, so it is not a failure of the exchange: 429 and 529 still get their kind.
	"backend_error": events.FailureNone,
	// A guardrail block and a plugin's refusal (pipeline.DeriveError, sessionevent.Deny).
	"blocked": events.FailureDenied,
	"policy":  events.FailureDenied,

	// pipeline.ErrorKind* (model/session.go).
	//
	// upgrade_declined: Cortex answers a WebSocket upgrade with 426 so the client uses HTTPS. Not a
	// failure (usage does not count it), and the 426 status says it.
	pipeline.ErrorKindUpgradeDeclined: events.FailureNone,
	// turn_interrupted: the client closed the WebSocket before the turn ended (Codex's Esc). That is
	// client_canceled: "the client left before the response ended".
	pipeline.ErrorKindTurnInterrupted: events.FailureClientCanceled,
	// destination_private: the egress guard refused the destination, and the request did not go
	// upstream. A gate of the host refused it.
	pipeline.ErrorKindDestinationPrivate: events.FailureDenied,
	// gateway_unavailable: the praxis hop answers 503 because cortex-gateway, its upstream, is not
	// ready or refuses the dial. Either cause is an upstream failure.
	pipeline.ErrorKindGatewayUnavailable: events.FailureUpstream,
	// upstream_unverified: the origin's certificate did not verify (tls_bridge.fail_closed).
	pipeline.ErrorKindUpstreamUnverified: events.FailureUpstreamTLS,
	// misdirected_request: a 421 for a request that names a host other than its tunnel's. Cortex
	// refuses it, and it does not go upstream.
	pipeline.ErrorKindMisdirectedRequest: events.FailureDenied,
	// not_tls: under tls_bridge.fail_closed, Cortex closes a connection whose first bytes are not a
	// TLS handshake. A refusal, and nothing goes upstream.
	pipeline.ErrorKindNotTLS: events.FailureDenied,
	// The two tunnel close kinds. A tunnel has no request event; they are here so the table is
	// complete. tls_handshake is the client's handshake with Cortex's bridge, so the failure is on
	// Cortex's side. dial_failed lost its Go error, so it gets the general upstream class.
	"tls_handshake": events.FailureProxy,
	"dial_failed":   events.FailureUpstream,
}

// failureOf is the generic failure class of pctx's request, for events.ResponseInput.Failure:
//
//  1. A request the pipeline denied (pctx.Outcome FinalAction deny) is FailureDenied. The gate is
//     the plugins entry with action deny (events.md §6.9.4).
//  2. Else the listener's explicit failure (pctx.Failure), through failureByKind.
//  3. A kind that is not in the table goes through as it is. events.ErrorKind makes it "other" (E1),
//     so a new kind shows up and is not lost.
//  4. No explicit failure is FailureNone: the status alone decides (429 rate_limited, 529
//     overloaded, else absent).
func failureOf(pctx *pipeline.Context) events.Failure {
	if o := pctx.Outcome(); o != nil && o.FinalAction == pipeline.OutcomeDeny {
		return events.FailureDenied
	}
	fail := pctx.Failure()
	if fail == nil || fail.Kind == "" {
		return events.FailureNone
	}
	if f, ok := failureByKind[fail.Kind]; ok {
		return f
	}
	return events.Failure(fail.Kind)
}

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
