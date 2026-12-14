package contextguru

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"

	bschemas "github.com/maximhq/bifrost/core/schemas"

	"github.com/rossoctl/context-guru/agent"
	cgcomponents "github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/effortoffer"
	"github.com/rossoctl/context-guru/lifecycle"
	"github.com/rossoctl/context-guru/schema"

	"github.com/rossoctl/cortex/core/pipeline"
)

// The effort offer (rossoctl/context-guru#1695): an answered effort offer becomes a per-message
// effort marker, so the effort level changes with no break of the prompt cache. The decisions are
// the library's (effortoffer.Apply, Refused, NoteRefused, Retract). This file is the host's part:
// where the step runs, the beta header, the resend, and the process-wide refusal flag.
//
// Cortex does not call lifecycle.Prepare, so the step is written here, in the same place as
// Prepare's step 7: last, on the final body, after tool deferral.

// effortStateKey is this plugin's key for effortState (see pipeline.SetState).
const effortStateKey = "context-guru-effortoffer"

// effortResendReason is the reason Resend names when it takes the marker out.
const effortResendReason = "effort_offer_refused"

// effortDeferResendReason is the reason Resend names when one resend takes out the marker AND
// deferral. It is one reason, because the accountant counts the rounds of a request from the
// number of reasons (upstream_rounds).
const effortDeferResendReason = "effort_offer_tool_defer_refused"

// effortState is one request's marker, kept on pctx for Resend, the billed-body hook and OnFinish.
type effortState struct {
	res effortoffer.Result
	// before is the body from before the effort step, after is the body with the marker.
	before, after []byte
	// key is thread.Key of the request: it holds the refusal flag.
	key string
	// hadBeta and beta are the client's own Anthropic-Beta header lines, so a resend sends them back.
	hadBeta bool
	beta    []string
	// resent says Resend took the marker out.
	resent bool
	// combined says that resend also took deferral out (resendEffort). Then the refusal has two
	// possible causes, and the thread gets no refusal flag.
	combined bool
}

// memKV is the refusal flag's store: in memory, safe for concurrent use, alive for the process.
// effortoffer.KV is two methods, and the flag is one byte per refused thread.
type memKV struct{ m sync.Map }

func (k *memKV) Get(key string) ([]byte, bool) {
	v, ok := k.m.Load(key)
	if !ok {
		return nil, false
	}
	return v.([]byte), true
}

func (k *memKV) Put(key string, payload []byte) { k.m.Store(key, bytes.Clone(payload)) }

var _ effortoffer.KV = (*memKV)(nil)

// noEffortResendOnce logs, once per process, that a listener cannot send the effort-less request.
var noEffortResendOnce sync.Once

// applyEffort is lifecycle.Prepare's step 7. It returns body unchanged unless an answered offer
// became a marker. mode is componentsModeFor(pctx). threadKey is thread.Key of the request, ""
// when the request has no session.
//
// Only a listener that resends a refused answer (pctx.Resendable) gets a marker: a gateway that
// strips the beta answers 400, and the marker comes back on every request of the thread. Without
// the resend the client would see that 400 each time.
func (p *ContextGuru) applyEffort(pctx *pipeline.Context, pipe *cgcomponents.Pipeline, mode cgcomponents.Mode, client agent.Client,
	provider bschemas.ModelProvider, api, threadKey string, body []byte) []byte {
	if threadKey == "" || !lifecycle.Enforcing(mode, false) || !pipe.EffortOffer() ||
		effortoffer.Refused(&p.effortKV, threadKey) {
		return body
	}
	if !pctx.Resendable() {
		noEffortResendOnce.Do(func() {
			slog.Warn("context-guru: the effort offer is off on this listener: it cannot send the request " +
				"again without the marker when the provider refuses it (only the forward proxy can)")
		})
		return body
	}
	// effortoffer.Apply fails open: a body it cannot read comes back unchanged.
	out, res := effortoffer.Apply(schema.WireFor(string(provider), api), client, body)
	if res.Applied == 0 {
		return body
	}
	if pctx.Headers == nil {
		pctx.Headers = http.Header{}
	}
	beta := slices.Clone(pctx.Headers.Values("Anthropic-Beta"))
	st := &effortState{res: res, before: body, after: out, key: threadKey, beta: beta, hadBeta: len(beta) > 0}
	// The API takes the marker only with its beta. The header is on the request, so a keep-alive
	// ping of this thread sends it too.
	pctx.Headers.Set("Anthropic-Beta", effortoffer.BetaHeader(st.beta))
	pipeline.SetState(pctx, effortStateKey, st)
	// The accountant prices the body without the marker, as in the proxy (Prepare.Done runs before
	// the step). With tool deferral on, its own hook (deferOps) strips the marker first.
	if d := pipeline.GetState[deferState](pctx, deferStateKey); d == nil || d.di == nil {
		pctx.SetBilledBody(func(forwarded []byte) ([]byte, bool) { return effortBilled(st, forwarded) })
	}
	return out
}

// effortBilled is the forwarded body as the provider bills it: the body from before the marker.
// A body another writer changed after the marker cannot be placed against the ops, so the
// accountant books no figure for it.
func effortBilled(st *effortState, forwarded []byte) ([]byte, bool) {
	switch {
	case bytes.Equal(forwarded, st.after):
		return st.before, false
	case bytes.Equal(forwarded, st.before):
		return forwarded, false
	}
	return forwarded, true
}

// withoutEffort is forwarded with this request's marker taken out, when forwarded is the body the
// effort step made. Tool deferral's billed-body hook reads it first.
func withoutEffort(pctx *pipeline.Context, forwarded []byte) []byte {
	if st := pipeline.GetState[effortState](pctx, effortStateKey); st != nil && bytes.Equal(forwarded, st.after) {
		return st.before
	}
	return forwarded
}

// resendEffort is the effort offer's part of Resend. On a 400 or 422 to a request that carries a
// marker, it sends a body without the marker, with the client's own Anthropic-Beta header, once. It
// runs before tool deferral's resend. body is the refused answer.
//
//   - A marker alone: the body from before the marker.
//   - A marker and deferred tools: one resend takes out both. It sends deferral's original
//     (tooldefer.Info.Orig, which has no marker). We cannot tell which of the two caused the 400,
//     and two resends would use both of the request's rounds (pipeline.MaxResends), so deferral's
//     missing-tool stub repair would have none left. The next refusal reaches deferral's own
//     resend, which still knows it is on its original (deferState.resent).
func (p *ContextGuru) resendEffort(pctx *pipeline.Context, status int, body []byte) bool {
	st := pipeline.GetState[effortState](pctx, effortStateKey)
	if st == nil || st.resent || (status != http.StatusBadRequest && status != http.StatusUnprocessableEntity) {
		return false
	}
	reason, next := effortResendReason, st.before
	d := pipeline.GetState[deferState](pctx, deferStateKey)
	if d != nil && d.di != nil && !d.resent {
		reason, next = effortDeferResendReason, d.di.Orig
	}
	if !pctx.SetBody(next) {
		return false
	}
	if st.hadBeta {
		pctx.Headers["Anthropic-Beta"] = slices.Clone(st.beta)
	} else {
		pctx.Headers.Del("Anthropic-Beta")
	}
	st.resent = true
	effortoffer.Retract(st.res)
	if reason == effortDeferResendReason {
		// Deferral's own state, as its Resend sets it for a first refusal (tooldefer.go).
		st.combined = true
		d.resent, d.refused, d.errBody = true, status, bytes.Clone(body)
	}
	pctx.MarkResend(reason)
	return true
}

// finishEffort records the refusal and writes the measurement line. The library notes a refusal
// only when the request without the marker is accepted (effortoffer.RetryRefused): then the marker
// was the cause. Here that is: the effort resend was the LAST resend of the request, and the final
// answer is a success. A later resend (tool deferral's) means the effort-less attempt was refused
// too, so the marker was not shown to be the cause and nothing is recorded.
//
// A combined resend (st.combined) took out the marker and deferral together. Nobody can tell which
// of the two the provider refused, so the thread gets NO refusal flag. Deferral keeps its own
// behavior (finishDefer): when the original is accepted it turns deferral off for the model, as it
// does for a request with no marker.
func (p *ContextGuru) finishEffort(pctx *pipeline.Context) {
	st := pipeline.GetState[effortState](pctx, effortStateKey)
	if st == nil {
		return
	}
	flagged := false
	if st.resent && !st.combined {
		reasons := pctx.ResendReasons()
		if len(reasons) > 0 && reasons[len(reasons)-1] == effortResendReason &&
			pctx.StatusCode > 0 && pctx.StatusCode < http.StatusBadRequest {
			effortoffer.NoteRefused(&p.effortKV, st.key)
			flagged = true
		}
	}
	logEffort(pctx, st, flagged)
}

// logEffort writes one line for a request that carried a marker: the measurement of the effort
// offer (what the marker kept, what the cache did) and the refusal path. Metadata only: counts,
// sizes, flags and a short hash of the thread key. No body text, no session id, no user id.
func logEffort(pctx *pipeline.Context, st *effortState, flagged bool) {
	var cacheRead, cacheWrite int
	if inf := pctx.Extensions.Inference; inf != nil {
		cacheRead, cacheWrite = inf.CacheReadTokens, inf.CacheWriteTokens
	}
	sum := sha256.Sum256([]byte(st.key))
	slog.Info("cg.effort_offer",
		"applied", st.res.Applied, "fresh", st.res.Fresh, "model", st.res.Model,
		"beta_set", hasEffortBeta(pctx.Headers),
		"resent", st.resent, "combined_resend", st.combined, "refused_flagged", flagged, "final_status", pctx.StatusCode,
		"cache_read_tokens", cacheRead, "cache_write_tokens", cacheWrite,
		"prefix_tokens_kept", st.res.PrefixTokensKept, "prefix_bytes", st.res.PrefixBytes,
		"thread_hash", hex.EncodeToString(sum[:6]))
}

// hasEffortBeta says whether the request, as it last went upstream, carries the effort beta.
func hasEffortBeta(h http.Header) bool {
	for _, v := range h.Values("Anthropic-Beta") {
		for _, f := range strings.Split(v, ",") {
			if strings.TrimSpace(f) == effortoffer.Beta {
				return true
			}
		}
	}
	return false
}
