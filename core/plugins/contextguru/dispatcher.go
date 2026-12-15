package contextguru

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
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
// Lock order: hold and Release run under the keeper's lock and take d.mu; Do runs outside the
// keeper's lock and takes only d.mu. Nothing here calls back into the keeper.
type cortexDispatcher struct {
	client *http.Client
	// rates resolves pricing.Resolver on every call: SetPricingResolver may run after Configure,
	// and a reload hands a new instance a new resolver (see Price).
	rates func() pricing.Resolver
	// sentinel is the plugin's per-process sentinel value, set on every ping so that one which
	// ever transits this proxy is recognised as the plugin's own call (ContextGuru.selfCall).
	sentinel string
	// now is the clock the incoming-ref idle TTL reads (incomingHolder). A test reassigns it to
	// drive expiry; production leaves it at time.Now.
	now func() time.Time

	mu   sync.Mutex
	next uint64
	held map[dispatch.Ref]heldTarget
	// incomingHolder indexes the per-request incoming-model refs (credHolds) by their dedup key and
	// owns their idle-TTL expiry. The generic hold-with-TTL mechanism lives in dispatchhost so this
	// plugin shares it with the proxy (accountant#150 Track B). Its values are the Refs whose
	// targets stay in held; a keep-alive hold (holdAt, dedupKey "") is not indexed here -- the
	// keeper releases those itself. Touched only under d.mu, so the holder needs no lock of its own.
	incomingHolder *dispatchhost.IdleHolder[string, dispatch.Ref]
}

type heldTarget struct {
	scheme, host string
	// basePath is the upstream's path prefix before the provider's API path ("/anthropic" for
	// "/anthropic/v1/messages"), "" when there is none. Do puts it before a library path.
	basePath string
	auth     []credmask.HeldHeader
	// dedupKey is set only for an incoming-model ref (incoming): it groups refs by (base,
	// credential) and is the key into incomingHolder, which owns the ref's last-use clock and its
	// incomingHoldTTL expiry. "" marks a keep-alive hold the keeper releases itself; Do does not
	// refresh the holder for one.
	dedupKey string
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
	d := &cortexDispatcher{client: &cc, now: time.Now, held: map[dispatch.Ref]heldTarget{}}
	// The holder reads d.now() on each call, so a test that reassigns d.now after construction is
	// honored. The whole hold/send/sweep path runs under d.mu, so the holder needs no lock of its own.
	d.incomingHolder = dispatchhost.NewIdleHolder[string, dispatch.Ref](incomingHoldTTL,
		func() time.Time { return d.now() })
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
// the keeper releases the Ref it gets back, so the entry carries no dedup key and is not indexed in
// incomingHolder.
func (d *cortexDispatcher) holdAt(scheme, host, basePath string, reqHeaders http.Header) dispatch.Ref {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.issueLocked(scheme, host, basePath, reqHeaders, "")
}

// incoming resolves the Ref for a per-request incoming-model call on the caller's own endpoint and
// credential (anthropicIncoming). Two calls for the same (scheme, host, basePath, credential) share
// one Ref and one last-use clock via incomingHolder, and an idle one expires after incomingHoldTTL:
// checked here, in Do (both touch the ref directly), and by sweepIncoming on the hold sweep's
// timer. The holder is the generic dispatchhost.IdleHolder, shared with the proxy (accountant#150
// Track B); adopting it is also why a long detached call no longer loses its credential mid-flight,
// because Do refreshes the ref's last-use too, not only the hold that first took it.
func (d *cortexDispatcher) incoming(scheme, host, basePath string, reqHeaders http.Header) dispatch.Ref {
	key := dispatchhost.DedupKey(dedupBase(scheme, host, basePath), authSlots(reqHeaders))
	d.mu.Lock()
	defer d.mu.Unlock()
	if ref, ok := d.incomingHolder.Get(key, d.releaseLocked); ok {
		return ref
	}
	ref := d.issueLocked(scheme, host, basePath, reqHeaders, key)
	d.incomingHolder.Put(key, ref)
	return ref
}

// issueLocked masks the request's credential (authHeaderNames only) and holds it under a new Ref.
// dedupKey "" is a keep-alive hold the keeper releases; a non-empty one marks an incoming-model ref
// (incoming). Runs under d.mu.
func (d *cortexDispatcher) issueLocked(scheme, host, basePath string, reqHeaders http.Header, dedupKey string) dispatch.Ref {
	auth := credmask.MaskHeaders(authSlots(reqHeaders))
	authBeta := tooldefer.AuthBetas(reqHeaders.Values("Anthropic-Beta"))
	if scheme == "" {
		scheme = "https"
	}
	d.next++
	ref := dispatch.Ref("cortex:" + strconv.FormatUint(d.next, 10))
	d.held[ref] = heldTarget{scheme: scheme, host: host, basePath: basePath, auth: auth,
		authBeta: authBeta, dedupKey: dedupKey}
	return ref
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
func (d *cortexDispatcher) Release(ref dispatch.Ref) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.releaseLocked(ref)
}

// releaseLocked zeroizes and forgets what ref held. Safe on an unknown Ref. Runs under d.mu; it is
// also incomingHolder's onEvict, so an expired or swept incoming ref frees its credential.
func (d *cortexDispatcher) releaseLocked(ref dispatch.Ref) {
	if h, ok := d.held[ref]; ok {
		credmask.ZeroHeaders(h.auth)
		delete(d.held, ref)
	}
}

// sweepIncoming drops every incoming ref idle past incomingHoldTTL as of now, releasing its
// credential. The hold sweep's timer (credHolds.startSweep) drives it, so a ref nothing asks about
// again is freed without waiting for a later request.
func (d *cortexDispatcher) sweepIncoming(now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.incomingHolder.Sweep(now, d.releaseLocked)
}

// releaseAllIncoming releases every incoming ref and resets the holder. Shutdown calls it: on a
// hot-reload this dispatcher is the old instance, which must hold no caller credential. Keep-alive
// holds (dedupKey "") are the keeper's to release and are left alone.
func (d *cortexDispatcher) releaseAllIncoming() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for ref, h := range d.held {
		if h.dedupKey != "" {
			credmask.ZeroHeaders(h.auth)
			delete(d.held, ref)
		}
	}
	d.incomingHolder = dispatchhost.NewIdleHolder[string, dispatch.Ref](incomingHoldTTL,
		func() time.Time { return d.now() })
}

// Do sends one request on a private copy of the held credential, so a Release while it is on the
// wire zeroizes the held bytes without touching the ones being sent.
func (d *cortexDispatcher) Do(ctx context.Context, req dispatch.Request) (dispatch.Response, error) {
	d.mu.Lock()
	h, ok := d.held[req.Ref]
	if ok && h.dedupKey != "" {
		// A Do counts as use too: without this a long detached call could get ErrNotHeld partway
		// through, once the last hold was more than incomingHoldTTL ago. Get refreshes a live ref's
		// last-use and evicts an idle one (releasing its target), so an expired ref falls through to
		// ErrNotHeld below. This refresh-on-Do is the drift fix accountant#150 Track B2 gains by
		// adopting dispatchhost.IdleHolder: before, only the hold that first took the credential
		// refreshed its TTL, so a long call could outlive its hold.
		if _, live := d.incomingHolder.Get(h.dedupKey, d.releaseLocked); !live {
			ok = false
		}
	}
	var auth []credmask.HeldHeader
	if ok {
		auth = make([]credmask.HeldHeader, len(h.auth))
		for i, a := range h.auth {
			auth[i] = a.Clone()
		}
	}
	d.mu.Unlock()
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
