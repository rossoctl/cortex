package contextguru

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/rossoctl/context-guru/credmask"
	"github.com/rossoctl/context-guru/dispatch"
	"github.com/rossoctl/context-guru/dispatchhost"
	"github.com/rossoctl/context-guru/tooldefer"
	"github.com/rossoctl/cortex/core/cost/pricing"
)

// authHeaderNames are the slots a provider credential arrives in. Held masked, per hold, only
// while the keeper tracks that entry (keepalive.Record.Hold), and zeroized on Release.
var authHeaderNames = []string{"Authorization", "x-api-key", "x-goog-api-key"}

// cortexDispatcher is the plugin's dispatch.Dispatcher: transport and credential custody only,
// for every call the engine's core makes (keep-alive pings today). The credential is the one the
// request carried when it left Cortex's pipeline — after any token-exchange or
// credential-injection plugin ran — because OnFinish reads pctx.Headers then.
//
// Lock order: hold and Release run under the keeper's lock and take only the table's leaf lock
// (dispatchhost.HeldTable); Do runs outside the keeper's lock. Nothing here calls back into the
// keeper.
type cortexDispatcher struct {
	client *http.Client
	// rates resolves pricing.Resolver on every call: SetPricingResolver may run after Configure,
	// and a reload hands a new instance a new resolver (see Price).
	rates func() pricing.Resolver
	// sentinel is the plugin's per-process sentinel value, set on every ping so that one which
	// ever transits this proxy is recognised as the plugin's own call (ContextGuru.selfCall).
	sentinel string
	// now is the clock the incoming-ref idle TTL reads. A test reassigns it to drive expiry;
	// production leaves it at time.Now.
	now func() time.Time
	// held is the Ref table: per Ref the upstream and the masked credential, with the custody
	// rules (zero on release, an idle TTL for an incoming ref refreshed on incoming AND Do, a clone
	// for each send) shared with the proxy (dispatchhost.HeldTable, accountant#150 Track B).
	held *dispatchhost.HeldTable[heldTarget]
}

type heldTarget struct {
	scheme, host string
	// basePath is the upstream's path prefix before the provider's API path ("/anthropic" for
	// "/anthropic/v1/messages"), "" when there is none. Do puts it before a library path.
	basePath string
	// authBeta is the oauth-* subset of the request's own Anthropic-Beta header
	// (tooldefer.AuthBetas), held alongside the credential so Do can set it on a call this
	// dispatcher makes on that credential's behalf. cheapmodel.Anthropic's own headers
	// (anthropicHeaders) carry no Anthropic-Beta at all: on a Claude subscription (OAuth) token,
	// direct api.anthropic.com traffic can need an oauth-* beta to authenticate, and without it
	// the incoming-model call 401s — fails open (the summarizer does nothing that turn), but
	// silently (review finding). authBeta has no credential in it: AuthBetas keeps only the
	// oauth-* values, which name a capability, not a secret.
	authBeta string
}

// newCortexDispatcher copies c and overrides CheckRedirect unconditionally, so refusing a
// redirect is a property of this dispatcher rather than something every caller must remember by
// passing newPingClient(local) — nothing else about c changes.
func newCortexDispatcher(c *http.Client) *cortexDispatcher {
	cc := *c
	cc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	d := &cortexDispatcher{client: &cc, now: time.Now}
	// The table reads d.now() on each call, so a test that reassigns d.now after construction is
	// honored.
	d.held = dispatchhost.NewHeldTable[heldTarget]("cortex:", incomingHoldTTL, func() time.Time { return d.now() })
	return d
}

// newPingClient is a standalone client for keep-alive pings.
//
// On a local install it never routes through HTTPS_PROXY: there HTTPS_PROXY points at Cortex
// itself, and a ping sent back into this proxy would be recorded as agent traffic. The sentinel
// header is the second guard. Off a local install it keeps ProxyFromEnvironment, because
// HTTPS_PROXY there is normally the cluster's own egress proxy (see modelTransport, which makes
// the same choice for the plugin's model calls, and its caveat). Before this, PR #1412's
// dispatcher pinned the proxy off everywhere.
//
// It never follows a redirect: Go's default client strips Authorization/Cookie on a cross-host
// redirect, but not x-api-key / x-goog-api-key, so a 307/308 could carry a credential header to a
// host the operator never intended it for. Matches core/tlsbridge/upstream.go's choice.
// IdleConnTimeout bounds how long an idle connection is kept around between pings, and
// MaxIdleConnsPerHost lets one sweep's pings for many sessions on one upstream reuse
// connections instead of paying a handshake each (Go's default keeps 2; #1546).
func newPingClient(local bool) *http.Client {
	tr := &http.Transport{Proxy: http.ProxyFromEnvironment, IdleConnTimeout: 90 * time.Second, MaxIdleConnsPerHost: 16}
	if local {
		tr.Proxy = nil
	}
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// hold captures the upstream and the credential a finished request carried, masked, and returns
// the Ref the keeper gives back to Do and Release.
func (d *cortexDispatcher) hold(scheme, host string, reqHeaders http.Header) dispatch.Ref {
	return d.holdAt(scheme, host, "", reqHeaders)
}

// holdAt is hold with the upstream's base path (see basePathOf). It is the keep-alive hold path:
// the keeper releases the Ref it gets back, so the table gives it no idle TTL.
func (d *cortexDispatcher) holdAt(scheme, host, basePath string, reqHeaders http.Header) dispatch.Ref {
	return d.held.Hold(newHeldTarget(scheme, host, basePath, reqHeaders), credmask.MaskHeaders(authSlots(reqHeaders)))
}

// incoming resolves the Ref for a per-request incoming-model call on the caller's own endpoint and
// credential (anthropicIncoming). Two calls for the same (scheme, host, basePath, credential) share
// one Ref, and an idle one expires after incomingHoldTTL. The table refreshes its last-use here and
// in Do, so a long detached call does not lose its credential partway through.
func (d *cortexDispatcher) incoming(scheme, host, basePath string, reqHeaders http.Header) dispatch.Ref {
	key := dispatchhost.DedupKey(dedupBase(scheme, host, basePath), authSlots(reqHeaders))
	return d.held.Incoming(key, func() (heldTarget, []credmask.HeldHeader) {
		return newHeldTarget(scheme, host, basePath, reqHeaders), credmask.MaskHeaders(authSlots(reqHeaders))
	})
}

// newHeldTarget is the upstream a Ref sends to, plus the request's oauth-* Anthropic-Beta.
func newHeldTarget(scheme, host, basePath string, reqHeaders http.Header) heldTarget {
	if scheme == "" {
		scheme = "https"
	}
	return heldTarget{scheme: scheme, host: host, basePath: basePath,
		authBeta: tooldefer.AuthBetas(reqHeaders.Values("Anthropic-Beta"))}
}

// dedupBase is the destination part of an incoming ref's dedup key: scheme, host and base path,
// without the credential. authSlots supplies the credential part.
func dedupBase(scheme, host, basePath string) string {
	return scheme + "\x00" + host + "\x00" + basePath
}

// authSlots is the request's credential headers (authHeaderNames) alone -- the only header values
// an incoming ref dedups and holds on. dispatchhost.DedupKey and credmask.MaskHeaders both read
// every value in the header they are given, so the auth-slot filter lives here, not in them.
func authSlots(h http.Header) http.Header {
	out := http.Header{}
	for _, name := range authHeaderNames {
		for _, v := range h.Values(name) {
			out.Add(name, v)
		}
	}
	return out
}

// Close releases the ping client's idle connections. Called from Shutdown so a hot-reloaded
// instance's connections do not linger past it.
func (d *cortexDispatcher) Close() {
	d.client.CloseIdleConnections()
}

// Release runs under the keeper's lock: zeroize and forget, nothing else.
func (d *cortexDispatcher) Release(ref dispatch.Ref) { d.held.Release(ref) }

// Do sends one request on a private copy of the held credential, so a Release while it is on the
// wire zeroizes the held bytes without touching the ones being sent. For an incoming ref the
// Lookup counts as use (see incoming).
func (d *cortexDispatcher) Do(ctx context.Context, req dispatch.Request) (dispatch.Response, error) {
	h, auth, ok := d.held.Lookup(req.Ref)
	defer credmask.ZeroHeaders(auth)
	if !ok || h.host == "" {
		return dispatch.Response{}, dispatch.ErrNotHeld
	}
	// The generic send (build the request, mask/wipe the credential, set ContentLength and GetBody
	// for a transport retry, read the bounded response) lives in dispatchhost so this plugin shares
	// it with the proxy (accountant#150 Track B). Only the host-coupled parts stay here: the URL
	// built from the held scheme/host/basePath, and the header hook (Outgoing.SetHeaders) that fills
	// the caller's own oauth-* Anthropic-Beta and sets the plugin sentinel.
	return dispatchhost.Send(ctx, d.client, dispatchhost.Outgoing{
		URL:    h.scheme + "://" + h.host + joinBasePath(h.basePath, req.Path),
		Method: req.Method,
		Body:   req.Body,
		Header: req.Header,
		Auth:   auth,
		SetHeaders: func(hd http.Header) {
			// Fill in the request's own oauth-* Anthropic-Beta, when the caller set none:
			// cheapmodel's own headers (anthropicHeaders) never set one, so without this a Claude
			// subscription (OAuth) token's incoming-model calls can 401 for a missing beta the
			// direct client always sent (review finding). A caller that DID set one
			// (tooldefer.RunProbeBeta's own beta argument) is left alone -- its choice is
			// deliberate, not an oversight to fill.
			if h.authBeta != "" && hd.Get("Anthropic-Beta") == "" {
				hd.Set("Anthropic-Beta", h.authBeta)
			}
			if d.sentinel != "" {
				hd.Set(sentinelHeader, d.sentinel)
			}
		},
	})
}

// Price prices from Cortex's own rate table, so the keeper's pre-flight ceiling and the cost the
// plugin logs are the same number (spec §9.1).
//
// Input, CacheRead and Output must be set: an unset rate on any of them is unknown, not free, and
// pricing it as zero would leave the ceiling unenforced for that model. CacheWrite is the
// exception — many tables (OpenAI's included) carry no separate cache-write rate, so an unset
// CacheWrite falls back to the Input rate rather than making the whole ping unpriced.
func (d *cortexDispatcher) Price(_ context.Context, endpoint, model string, promptTokens int64) (dispatch.Price, bool) {
	out, set, ok := tierPrice(d.rates, endpoint, model, int(promptTokens))
	if !ok || !set.input || !set.cacheRead || !set.output {
		return dispatch.Price{}, false
	}
	if !set.cacheWrite {
		out.CacheWrite = out.Input
	}
	return out, true
}

// tierSet says which of a model's four rates its price table sets.
type tierSet struct{ input, cacheRead, output, cacheWrite bool }

// tierPrice reads the model's four rates on endpoint, leaving an unset one at zero, and reports
// which are set. ok is false only when there is no resolver or no model. Price and probePricer
// share it and apply their own rule to the set tiers.
func tierPrice(rates func() pricing.Resolver, endpoint, model string, promptTokens int) (dispatch.Price, tierSet, bool) {
	if rates == nil || model == "" {
		return dispatch.Price{}, tierSet{}, false
	}
	res := rates()
	if res == nil {
		return dispatch.Price{}, tierSet{}, false
	}
	r, _ := res.Resolve(endpoint, model, promptTokens)
	read := func(t pricing.Tier) (float64, bool) {
		if v, ok := r.For(t); ok {
			return v, true
		}
		return 0, false
	}
	var out dispatch.Price
	var set tierSet
	out.Input, set.input = read(pricing.TierInput)
	out.CacheRead, set.cacheRead = read(pricing.TierCacheRead)
	out.Output, set.output = read(pricing.TierOutput)
	out.CacheWrite, set.cacheWrite = read(pricing.TierCacheWrite)
	return out, set, true
}

// basePathOf is the incoming path minus the provider's API path: "/anthropic/v1/messages" gives
// "/anthropic". It is "" when the path has no prefix or ends in no known API path, so an unknown
// shape keeps the old URL (fail open).
func basePathOf(path string) string {
	for _, s := range inferencePaths {
		if strings.HasSuffix(path, s) {
			return strings.TrimSuffix(path, s)
		}
	}
	return ""
}

// joinBasePath puts base before a library path. A path that already starts with base (a ping
// replays the incoming path, prefix included) stays as it is.
func joinBasePath(base, path string) string {
	if base == "" || path == base || strings.HasPrefix(path, base+"/") {
		return path
	}
	return base + path
}
