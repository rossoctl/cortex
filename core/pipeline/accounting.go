package pipeline

import (
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/rossoctl/accountant"
)

// RequestAccountant is the per-request hook the accountant host (core/accounting.Host)
// implements. Pipeline.Run calls RequestStart before the first plugin and RequestEnd after
// the last one, on a request the pipeline let through.
//
// The hook lives in Run, not in each listener (the design put it in the listeners, §5.3a):
// Run is the one place every listener passes that sees the body before the first plugin and
// after the last, so the three listeners need no change of their own.
//
// RequestEnd is not called on a Reject or a cancel. A refused request never went upstream, so
// there is nothing to account for, and no work may start for it (Review Focus 1). Both calls
// run on the request goroutine and must return at once: the host does its hashing on a
// goroutine of its own.
//
// RequestFinish is called once per request too, from RunFinish, after the response has been
// written to the wire -- whether or not anything downstream ever asked the host to price the
// request (no inference extension, zero usage with no decided response, or a usage report
// settle refused all mean no caller ever reaches Host.Compute). A host that keeps open
// per-request state until it is priced, dropped or refused (core/accounting.Host, with
// accountant/host/record.Recorder.TrackRequests on) needs this call to release that state for a
// request nothing else ever asks it to finish pricing, or it leaks for the life of the process
// (cortex#2556 round 3 review). Called even when RequestEnd was not (a Reject or a cancel): an
// implementation reads no pctx state it would have set there as a result.
type RequestAccountant interface {
	RequestStart(pctx *Context)
	RequestEnd(pctx *Context)
	RequestFinish(pctx *Context)
}

// WithAccountant attaches the process's accountant host to the pipeline. With one set, Run
// keeps the client body (ClientBody) and calls the hooks, and NeedsRequestBody is true, so
// every listener buffers the request body. A nil a attaches nothing.
//
// Only the outbound chain gets one: inference requests leave through it, and the host is
// process-scoped, so the pipelines a reload builds share it and its Tracker state.
func WithAccountant(a RequestAccountant) Option {
	return func(o *options) {
		o.accountant = a
	}
}

// ClientBody is the request body as the client sent it, before the first plugin ran. Nil when
// the pipeline has no accountant: nothing is kept then.
//
// It is the listener's own slice, not a copy. That is safe because SetBody replaces pctx.Body
// rather than writing into it, so a mutator's rewrite leaves the client's bytes as they were.
// A plugin must not write into pctx.Body in place; none does.
func (c *Context) ClientBody() []byte { return c.clientBody }

// SetClientView sets how the accountant host reads the client body. The host calls f once, off
// the request goroutine, with ClientBody, and reads the body f returns as the client's.
//
// A plugin that takes bytes out of a request and reports no operation for them needs it: the
// library ties the client body to the forwarded body by section sizes (the sum check), and an
// edit no operation describes breaks the tie, so the request books no saving. context-guru's
// removal of its own cg-skills lines is one (apply.ClientForAccountant). f must return the client
// body itself when it cannot place the change. Under on_error: observe the call does nothing,
// because the change was not sent.
func (c *Context) SetClientView(f func(client []byte) []byte) {
	if f != nil && c.Observing() {
		return
	}
	c.clientView = f
}

// ClientView returns the function SetClientView set, or nil when no plugin set one.
func (c *Context) ClientView() func(client []byte) []byte { return c.clientView }

// SetBilledBody sets how the accountant host reads the forwarded body as the provider bills
// it (accountant R56). The host calls f once, in RequestEnd, with the body that goes upstream,
// and records the body f returns. unplaced true means the change cannot be described to the
// library: the host books no figure for the request (SkipInput.UnplacedDeferral).
//
// context-guru's tool deferral needs it: a tool with defer_loading stays in the bytes sent, but
// the provider bills no definition for it. RequestEnd reads the hook before the first send, so
// a Resender does not need to clear it on a resend; the one nil call is OnRequest's own, for a
// write that SetBody did not apply. Under on_error: observe the call does nothing, because the
// change was not sent.
func (c *Context) SetBilledBody(f func(forwarded []byte) (billed []byte, unplaced bool)) {
	if f != nil && c.Observing() {
		return
	}
	c.billed = f
}

// BilledBody returns forwarded as the provider bills it: forwarded itself when no plugin set
// SetBilledBody. See SetBilledBody.
func (c *Context) BilledBody(forwarded []byte) (billed []byte, unplaced bool) {
	if c.billed == nil {
		return forwarded, false
	}
	return c.billed(forwarded)
}

// ReportOps records the context operations a plugin made on this request, for the accountant
// (accountant/docs/cortex-wiring.md W5.1). The ops are kept in call order, which is pipeline
// order.
//
// The framework stamps two fields, so a plugin does not have to know its own name or policy:
// Operator is set to the plugin's name when the plugin left it empty, and DryRun is set when the
// plugin runs under on_error: observe, because its write was computed and not sent. A DryRun the
// plugin set itself is kept. A plugin whose write did not apply reports the op with DryRun set,
// or no op.
//
// The stamp reads the plugin being dispatched, so ReportOps belongs on the request goroutine,
// inside OnRequest. A report from any other goroutine uses OpReporter.
func (c *Context) ReportOps(ops ...accountant.Operation) {
	if len(ops) == 0 {
		return
	}
	operator, dryRun := c.currentPlugin, c.currentPolicy == ErrorPolicyObserve
	c.appendOps(operator, dryRun, ops)
}

// OpReporter is a goroutine-safe handle for reporting context operations under a fixed operator
// name and dry-run state, captured once on the request goroutine via Context.OpReporter. It is
// the form for a report that may come from a goroutine other than the request's: an engine's
// model call, which context-guru makes on goroutines of its own.
//
// Keeping operator and dryRun inside OpReporter, rather than accepted as Report arguments, keeps
// the Operator stamp under the framework's control: a plugin gets a reporter for the plugin
// dispatching it, and cannot ask to report under another plugin's name (accountant/docs/
// cortex-wiring.md W5.1: "The framework sets Operator. A plugin cannot report under another
// plugin's name.").
type OpReporter struct {
	c        *Context
	operator string
	dryRun   bool
}

// OpReporter captures the plugin being dispatched and its policy (Observing) now, on the request
// goroutine, so the returned OpReporter's Report method can be called later from any goroutine.
func (c *Context) OpReporter() OpReporter {
	return OpReporter{c: c, operator: c.currentPlugin, dryRun: c.currentPolicy == ErrorPolicyObserve}
}

// Report records ops like Context.ReportOps, under the operator and dry-run state r was built
// with.
//
// Pipeline.Run seals the request's op list right before it hands the list to the accountant. An
// op reported after the seal (a model call that finished after its request, such as a background
// summarizer) goes to the accountant's LateOpsAccountant handler, with Call.Detached set. Report
// returns false when an op was dropped: the accountant has no handler, or the handler refused
// it. Each dropped op is counted in LateOpsDropped. The zero OpReporter belongs to no request:
// it reports nothing and returns false.
func (r OpReporter) Report(ops ...accountant.Operation) bool {
	if r.c == nil {
		return false
	}
	if len(ops) == 0 {
		return true
	}
	return r.c.appendOps(r.operator, r.dryRun, ops)
}

func (c *Context) appendOps(operator string, dryRun bool, ops []accountant.Operation) bool {
	c.opsMu.Lock()
	if c.opsSealed {
		late := c.lateOps
		c.opsMu.Unlock()
		return lateOps(late, stampOps(operator, dryRun, ops, true))
	}
	defer c.opsMu.Unlock()
	c.reportedOps = append(c.reportedOps, stampOps(operator, dryRun, ops, false)...)
	return true
}

// stampOps returns ops with the framework's stamps: Operator when the op left it empty, and
// DryRun under on_error: observe. detached also sets Call.Detached, on a copy of the Call, so
// the caller's ModelCall is not changed.
func stampOps(operator string, dryRun bool, ops []accountant.Operation, detached bool) []accountant.Operation {
	out := make([]accountant.Operation, 0, len(ops))
	for _, op := range ops {
		if op.Operator == "" {
			op.Operator = operator
		}
		if dryRun {
			op.DryRun = true
		}
		if detached && op.Call != nil {
			call := *op.Call
			call.Detached = true
			op.Call = &call
		}
		out = append(out, op)
	}
	return out
}

// lateOps hands ops reported after the seal to the accountant's handler, and counts the ones it
// did not keep in lateOpsDropped. It runs with no lock held: the handler is the accountant's.
func lateOps(handler func([]accountant.Operation) int, ops []accountant.Operation) bool {
	kept := 0
	if handler != nil {
		kept = handler(ops)
	}
	if dropped := len(ops) - kept; dropped > 0 {
		lateOpsDropped.Add(int64(dropped))
		slog.Debug("pipeline: context operation reported after the request was accounted; dropped",
			"operator", ops[0].Operator, "ops", dropped)
		return false
	}
	return true
}

// LateOpsAccountant is an optional RequestAccountant capability: it books the context operations
// reported after the request's op list was sealed (Context.OpReporter). A model call that an
// engine detaches from its request, such as a background summarizer, finishes then, and its cost
// is real (cortex#2140).
//
// Run calls LateOps on the request goroutine, right before it seals the list and calls
// RequestEnd, so the accountant can read pctx there and keep what it needs. pctx must not be read
// after LateOps returns. The handler it returns may be nil (nothing to book for this request). It
// is called from any goroutine, with no pipeline lock held, once for each late Report. It must
// not block, and it returns how many of the ops it kept; the pipeline counts the rest in
// LateOpsDropped.
type LateOpsAccountant interface {
	LateOps(pctx *Context) func(ops []accountant.Operation) (kept int)
}

// lateHandler is a's handler for pctx's late ops, or nil when a has no LateOpsAccountant.
func lateHandler(a RequestAccountant, pctx *Context) func([]accountant.Operation) int {
	if la, ok := a.(LateOpsAccountant); ok {
		return la.LateOps(pctx)
	}
	return nil
}

// sealOps closes the op list: Run calls it right before RequestEnd reads ReportedOps. An op
// reported after it goes to late (see LateOpsAccountant); a nil late drops it.
func (c *Context) sealOps(late func([]accountant.Operation) int) {
	c.opsMu.Lock()
	c.opsSealed = true
	c.lateOps = late
	c.opsMu.Unlock()
}

// lateOpsDropped counts, per process, the ops reported after their request's list was sealed that
// no LateOpsAccountant kept.
var lateOpsDropped atomic.Int64

// LateOpsDropped returns how many context operations this process dropped because they were
// reported after their request was handed to the accountant (OpReporter.Report), and the
// accountant did not book them: it has no LateOpsAccountant, or the request had no session, or
// the op was not a spend.
func LateOpsDropped() int64 { return lateOpsDropped.Load() }

// ReportedOps returns a copy of the ops reported so far, in the order they were reported.
func (c *Context) ReportedOps() []accountant.Operation {
	c.opsMu.Lock()
	defer c.opsMu.Unlock()
	if len(c.reportedOps) == 0 {
		return nil
	}
	return append([]accountant.Operation(nil), c.reportedOps...)
}

// SetAccountingThread names the accountant thread for this request, overriding the default rule
// (core/accounting.ThreadOf: "main", or the subagent id). The context-guru plugin calls it with
// its own thread split, which it builds from prefix continuity. An empty id is ignored, so a
// plugin that could not name a thread leaves an earlier choice, or the default, in place.
func (c *Context) SetAccountingThread(id, parent string) {
	if id == "" {
		return
	}
	c.accountingThread, c.accountingParent, c.accountingThreadSet = id, parent, true
}

// AccountingThread returns the thread SetAccountingThread named, with ok false when none did.
func (c *Context) AccountingThread() (id, parent string, ok bool) {
	return c.accountingThread, c.accountingParent, c.accountingThreadSet
}

// SetClientCompaction records that this request is the first one after a client compaction
// (accountant R55). The context-guru plugin calls it from its thread tracker. The accounting host
// passes it to the accountant as RequestMeta.Compaction. An empty trigger is ignored, so a plugin
// that saw no compaction leaves an earlier verdict in place.
func (c *Context) SetClientCompaction(t accountant.CompactionTrigger) {
	if t == "" {
		return
	}
	c.clientCompaction = t
}

// ClientCompaction returns the verdict SetClientCompaction recorded, or "" when none did.
func (c *Context) ClientCompaction() accountant.CompactionTrigger {
	return c.clientCompaction
}

// SetThreadInherits records that this request's thread is brand new to the tracker AND inherited
// another thread's content (context-guru's thread.Result.InheritsFrom, true only the one time a
// thread id is first seen -- never again on that same thread's later requests). The context-guru
// plugin calls it from its thread tracker, for a header-named subagent thread exactly as for a
// prefix-continuity one. This is NOT the same thing as the accounting Thread.Parent
// (SetAccountingThread/core/accounting.ThreadOf): that is a thread's lineage, set the same on
// every one of its requests; this is a one-request signal, for callers such as
// eventfacts.TriggerInput.HasParent (trigger.kind's subagent_start rule) that need to know only
// the thread's first request. false is ignored, so a plugin that saw no inherit leaves an earlier
// true in place -- there is at most one true verdict to record per request.
func (c *Context) SetThreadInherits(inherits bool) {
	if !inherits {
		return
	}
	c.threadInherits = true
}

// ThreadInherits returns what SetThreadInherits last recorded for this request, false when no
// plugin called it.
func (c *Context) ThreadInherits() bool {
	return c.threadInherits
}

// SetBillingOverride tells the accountant to price this request on mode instead of the client's
// own credential (BillingSnapshot), because a plugin has replaced the outbound credential.
// BillingSnapshot was taken before any plugin ran, and the credential that went out is the one
// the destination bills (rossoctl/cortex#2074). A plugin normally calls it through
// SetBillingFromOwnKey or SetBillingIfAPIKey. A mode of "" leaves an earlier override, or the
// client's snapshot, in place. The LAST call before RequestEnd wins, so a request routed more
// than once is billed on the credential that actually went out.
func (c *Context) SetBillingOverride(mode accountant.BillingMode) {
	if mode == "" {
		return
	}
	c.billingOverride, c.billingOverrideSet = mode, true
}

// ownCredentialHeaders are the headers a credential-writing plugin (inference-router's setAuth,
// static-inject) can actually replace. credentialHeadersOnly copies only these out of Headers.
var ownCredentialHeaders = []string{"Authorization", "X-Api-Key", "X-Goog-Api-Key", "Api-Key"}

// credentialHeadersOnly returns a new http.Header carrying only h's ownCredentialHeaders values,
// matched case-insensitively (a header map built from a non-Go source, or one the client itself
// set, may carry any case — accountant.BillingFrom's own headerGet scans this way too). It does
// not modify h.
//
// SetBillingFromOwnKey and SetBillingIfAPIKey call BillingFrom on this, not on the full outbound
// Headers: since accountant v0.29.0 checks a host-and-path rule (ChatGPT's chatgpt-account-id)
// ahead of a header-only one (an sk- API key), a client header neither helper's plugin ever
// touches — Chatgpt-Account-Id from a Codex client on a ChatGPT login — would otherwise outrank
// the server's own freshly written key and misclassify it as a subscription login
// (rossoctl/cortex#2590 review finding).
func credentialHeadersOnly(h http.Header) http.Header {
	out := http.Header{}
	for k, v := range h {
		for _, name := range ownCredentialHeaders {
			if strings.EqualFold(k, name) {
				out[k] = v
				break
			}
		}
	}
	return out
}

// SetBillingFromOwnKey overrides the basis with what the credential now on Headers implies. Call it
// after a plugin writes a key from its own config (inference-router's server key, static-inject's
// key). It reads accountant.BillingFrom (the fixed list only, no destination) on
// credentialHeadersOnly, not the full outbound Headers, and not BillingSnapshot's classifier: a
// server's own configured key names no client destination to match a host rule against, and a
// leftover client header the plugin never wrote must not outrank it. Since accountant v0.29.0 any
// credential BillingFrom cannot place more specifically already defaults to BillingAPI. The
// manual BillingUnknown -> BillingAPI step below still matters for the shapes that default stops
// short of — no credential at all, or Basic auth — because a configured key is always an API key,
// and BillingUnknown would drop its cost and saving from every dollar total.
func (c *Context) SetBillingFromOwnKey() {
	mode := accountant.BillingFrom(credentialHeadersOnly(c.Headers)).Mode
	if mode == accountant.BillingUnknown {
		mode = accountant.BillingAPI
	}
	c.SetBillingOverride(mode)
}

// SetBillingIfAPIKey overrides the basis with BillingAPI only when the credential now on Headers
// reads as an API key. Call it after a plugin writes a credential it got for the client
// (token-exchange, tokenbroker). An API key is billed per token, whoever owns it. Like
// SetBillingFromOwnKey, it reads accountant.BillingFrom on credentialHeadersOnly, not the full
// outbound Headers: a leftover client header the plugin never wrote (Chatgpt-Account-Id, say)
// must not outrank the credential the plugin actually set.
//
// Since accountant v0.29.0, BillingFrom's default is BillingAPI for any credential it cannot
// place more specifically — an IdP's JWT included, unless its header or host names a known
// subscription login (ChatGPT's chatgpt-account-id, Gemini Code Assist's host and path). So a
// token-exchange or tokenbroker JWT that carries no such marker now overrides the basis to
// BillingAPI here, where it used to leave an earlier override (the client's own BillingSnapshot,
// or a prior plugin's call) in place. That is the fix: the credential this server hands the
// destination is what the destination bills, and a plain IdP JWT is not a subscription login.
func (c *Context) SetBillingIfAPIKey() {
	if accountant.BillingFrom(credentialHeadersOnly(c.Headers)).Mode == accountant.BillingAPI {
		c.SetBillingOverride(accountant.BillingAPI)
	}
}

// BillingOverride returns the mode SetBillingOverride pinned, with ok false when no plugin
// called it — the common case, where the client's own credential (BillingSnapshot) is the one
// that reaches the destination unchanged.
func (c *Context) BillingOverride() (mode accountant.BillingMode, ok bool) {
	return c.billingOverride, c.billingOverrideSet
}

// billingClassifier is the classifier BillingSnapshot calls. nil runs accountant's fixed list
// only, with no host rules — the same behavior accountant.BillingFrom gave before v0.29.0 added
// accountant.BillingClassifier. Cortex adds no rule of its own yet (rossoctl/cortex#2590); this
// is the seam a later change fills, replacing nil with the result of
// accountant.NewBillingClassifier(rules...), to add them without touching BillingSnapshot.
var billingClassifier *accountant.BillingClassifier

// BillingSnapshot returns billingClassifier.Classify of the client's request — its credential
// header, destination host and path — as they stood the FIRST time this pctx was handed to a
// Pipeline.Run — before any plugin, inbound or outbound, can have rewritten the credential header
// or redirected the request. Computed and cached lazily, so a caller that reaches it before any
// Run (a test, or a listener that reads it itself) still gets a stable answer: once taken, the
// snapshot never changes, even if Headers, Host or Path change later.
//
// Why it has to be this early: what the classifier must see is the CLIENT's own credential and
// destination, and the outbound chain's own plugins replace the credential before the request
// leaves — token-exchange, tokenbroker, inference-router's setKey and staticinject all rewrite
// Authorization — and a routing plugin's Redirect (destination.go) replaces Host and Path in
// place, in the same fields this reads. Read after either, the mode would be misclassified (often
// as "unknown", which drops every saving out of the dollar totals), or priced against the wrong
// destination.
//
// No shipped listener shares one pctx between chains: extproc builds a fresh one in each of
// handleInbound, handleInboundBody, handleOutbound and handleOutboundBody; reverseproxy runs only
// the inbound chain and forwardproxy only the outbound one. Pipeline.Run still calls this on every
// direction's Pipeline, so a listener that did run both chains on one pctx would get the
// snapshot from the first Run, before an inbound rewrite (jwt-validation's placeholder_mode) or a
// redirect too.
func (c *Context) BillingSnapshot() accountant.Billing {
	if !c.billingSet {
		c.billing, c.billingSet = billingClassifier.Classify(accountant.BillingRequest{
			Header: c.Headers,
			Host:   c.Host,
			Path:   c.Path,
		}), true
	}
	return c.billing
}
