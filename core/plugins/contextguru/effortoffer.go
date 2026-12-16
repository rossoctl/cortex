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

	"github.com/rossoctl/context-guru/effortoffer"

	"github.com/rossoctl/cortex/core/pipeline"
)

// The effort offer (rossoctl/context-guru#1695, #1758): an answered effort offer becomes a per-message
// effort marker, so the effort level changes with no break of the prompt cache. The decisions are the
// library's: apply.BodyOpts places the marker (effortoffer.Place) when this host opts in
// (apply.Opts.EffortHostHandles) and hands the request's part as Trace.Effort (effortoffer.Run). This
// file is the host's part: the beta header on every send, the resend without the marker, Settle, and
// the log line. It copies no effort logic.

// effortStateKey is this plugin's key for effortState (see pipeline.SetState).
const effortStateKey = "context-guru-effortoffer"

// effortResendReason is the reason Resend names when it takes the marker out.
const effortResendReason = "effort_offer_refused"

// effortDeferResendReason is the reason Resend names when one resend takes out the marker AND
// deferral. It is one reason, because the accountant counts the rounds of a request from the
// number of reasons (upstream_rounds).
const effortDeferResendReason = "effort_offer_tool_defer_refused"

// effortState is one request's marker, kept on pctx for Resend, the billed-body hook, recordFor and
// OnFinish.
type effortState struct {
	// run is Trace.Effort: the beta, the body without the marker and the refusal rule.
	run *effortoffer.Run
	// guide is the bytes the effort guide block added to this request (0 when none).
	guide int
	// hadBeta and beta are the client's own Anthropic-Beta header lines, so a resend sends them back.
	hadBeta bool
	beta    []string
	// resent says Resend took the marker out.
	resent bool
	// combined says that resend also took deferral out (resendEffort). Then the refusal has two
	// possible causes, and the thread gets no refusal flag.
	combined bool
}

// noEffortResendOnce logs, once per process, that a listener cannot send the effort-less request.
var noEffortResendOnce sync.Once

// effortHandles is apply.Opts.EffortHostHandles for this request: the opt-in to the marker. Only a
// listener that resends a refused answer (pctx.Resendable) opts in: a gateway that strips the beta
// answers 400, and the marker comes back on every request of the thread. Without the resend the
// client would see that 400 each time.
func effortHandles(pctx *pipeline.Context) bool {
	if pctx.Resendable() {
		return true
	}
	noEffortResendOnce.Do(func() {
		slog.Warn("context-guru: the effort offer is off on this listener: it cannot send the request " +
			"again without the marker when the provider refuses it (only the forward proxy can)")
	})
	return false
}

// noteEffort starts the host's part for a request whose marker went upstream (the body SetBody
// applied): the beta header on the request, and the state the later steps read. run is
// res.Trace.Effort, nil for a request with no marker. The request's own header lines are kept for
// the resend. The marker needs the beta on every send of the body, so the header is on pctx
// and a keep-alive ping of this thread sends it too (pingHeader).
func noteEffort(pctx *pipeline.Context, run *effortoffer.Run, guideBytes int) *effortState {
	if run == nil {
		return nil
	}
	if pctx.Headers == nil {
		pctx.Headers = http.Header{}
	}
	beta := slices.Clone(pctx.Headers.Values("Anthropic-Beta"))
	st := &effortState{run: run, guide: guideBytes, beta: beta, hadBeta: len(beta) > 0}
	pctx.Headers.Set("Anthropic-Beta", run.BetaHeader(st.beta))
	pipeline.SetState(pctx, effortStateKey, st)
	return st
}

// effortRun is the request's Run, nil when the request carries no marker (or its marker was taken
// out by a resend).
func effortRun(pctx *pipeline.Context) *effortoffer.Run {
	if st := pipeline.GetState[effortState](pctx, effortStateKey); st != nil {
		return st.run
	}
	return nil
}

// withoutEffort is forwarded with this request's marker taken out. ok is false when the marker cannot
// be found exactly: the caller must then book no figure. A request with no marker gives forwarded
// itself.
func withoutEffort(pctx *pipeline.Context, forwarded []byte) (out []byte, ok bool) {
	return effortRun(pctx).Without(forwarded)
}

// effortBilled is the forwarded body as the provider bills it: the body without the marker, since the
// marker is no operation and the operations' positions are those of the body without it. unplaced is
// true when the marker cannot be found, so the accountant books no figure.
func effortBilled(run *effortoffer.Run) func(forwarded []byte) ([]byte, bool) {
	return func(forwarded []byte) ([]byte, bool) {
		out, ok := run.Without(forwarded)
		return out, !ok
	}
}

// pingHeader is the header a keep-alive ping of this request sends. The ping body is the body that
// went upstream last: when it still carries the marker, the ping needs the beta too, whatever else
// changed pctx.Headers after OnRequest. After a resend the body has no marker and the header is the
// client's own.
func pingHeader(pctx *pipeline.Context) http.Header {
	st := pipeline.GetState[effortState](pctx, effortStateKey)
	if st == nil || st.resent {
		return pctx.Headers
	}
	h := pctx.Headers.Clone()
	if h == nil {
		h = http.Header{}
	}
	h.Set("Anthropic-Beta", st.run.BetaHeader(st.beta))
	return h
}

// resendEffort is the effort offer's part of Resend. On a 400 or 422 to a request that carries a
// marker, it sends the body without the marker (Run.Without), with the client's own Anthropic-Beta
// header, once. It runs before tool deferral's resend. body is the refused answer.
//
//   - A marker alone: Without of the body that was refused (pctx.Body).
//   - A marker and deferred tools: one resend takes out both. It sends Without of deferral's
//     original (tooldefer.Info.Orig, which still has the marker). We cannot tell which of the two
//     caused the 400, and two resends would use both of the request's rounds (pipeline.MaxResends),
//     so deferral's missing-tool stub repair would have none left. The next refusal reaches
//     deferral's own resend, which still knows it is on its original (deferState.resent).
//
// When the marker cannot be found exactly (Without says not ok), nothing is resent: the client
// sees the answer of the request it sent.
func (p *ContextGuru) resendEffort(pctx *pipeline.Context, status int, body []byte) bool {
	st := pipeline.GetState[effortState](pctx, effortStateKey)
	if st == nil || st.resent || (status != http.StatusBadRequest && status != http.StatusUnprocessableEntity) {
		return false
	}
	reason, from := effortResendReason, pctx.Body
	d := pipeline.GetState[deferState](pctx, deferStateKey)
	if d != nil && d.di != nil && !d.resent {
		reason, from = effortDeferResendReason, d.di.Orig
	}
	next, ok := st.run.Without(from)
	if !ok || !pctx.SetBody(next) {
		return false
	}
	if st.hadBeta {
		pctx.Headers["Anthropic-Beta"] = slices.Clone(st.beta)
	} else {
		pctx.Headers.Del("Anthropic-Beta")
	}
	st.resent = true
	if reason == effortDeferResendReason {
		// Deferral's own state, as its Resend sets it for a first refusal (tooldefer.go).
		st.combined = true
		d.resent, d.refused, d.errBody = true, status, bytes.Clone(body)
	}
	pctx.MarkResend(reason)
	return true
}

// finishEffort settles the refusal and writes the log line. Run.Settle records the refusal flag
// only when the marker-free send is accepted, and takes the markers out of the process totals once.
// The marker is shown to be the cause only when the effort resend was the LAST resend of the
// request: a later resend (tool deferral's) means the effort-less attempt was refused too, and then
// the final status is of the later body, so nothing is recorded.
//
// A combined resend took out the marker and deferral together. Nobody can tell which of the two the
// provider refused, so the thread gets NO refusal flag: Settle gets status 0, which retracts the
// totals and records nothing. Deferral keeps its own behavior (finishDefer): when the original is
// accepted it turns deferral off for the model, as it does for a request with no marker.
func (p *ContextGuru) finishEffort(pctx *pipeline.Context) {
	st := pipeline.GetState[effortState](pctx, effortStateKey)
	if st == nil {
		return
	}
	flagged := false
	if st.resent {
		status := 0
		if !st.combined {
			if reasons := pctx.ResendReasons(); len(reasons) > 0 && reasons[len(reasons)-1] == effortResendReason {
				status = pctx.StatusCode
			}
		}
		flagged = st.run.Settle(p.store, status)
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
	res := st.run.Result
	sum := sha256.Sum256([]byte(st.run.ThreadKey))
	slog.Info("cg.effort_offer",
		"applied", res.Applied, "fresh", res.Fresh, "model", res.Model,
		"beta_set", hasEffortBeta(pctx.Headers), "guide_bytes", st.guide,
		"resent", st.resent, "combined_resend", st.combined, "refused_flagged", flagged, "final_status", pctx.StatusCode,
		"cache_read_tokens", cacheRead, "cache_write_tokens", cacheWrite,
		"prefix_tokens_kept", res.PrefixTokensKept, "prefix_bytes", res.PrefixBytes,
		"thread_hash", hex.EncodeToString(sum[:6]))
}

// logEffortGuide writes one metadata-only line for a request that got the effort guide block but no
// marker: the bytes added and the model. No text of the guide, no text of the request.
func logEffortGuide(g effortoffer.GuideRow) {
	slog.Info("cg.effort_guide", "bytes", g.Bytes, "tokens", g.Tokens, "model", g.Model)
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
