package contextguru

import (
	"context"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/agent"
	agentall "github.com/rossoctl/context-guru/agent/all"
	"github.com/rossoctl/context-guru/compactionpoint"
	cgcomponents "github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/lifecycle"
	"github.com/rossoctl/context-guru/models"
	"github.com/rossoctl/context-guru/models/litellm"
	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/cost/pricing"
	"github.com/rossoctl/cortex/core/pipeline"
)

// componentsModeFor maps the pipeline's error policy to context-guru's operating mode. A plugin
// dispatched under on_error: observe runs on a copy whose output is discarded, so it reports
// components.ModeObserve; otherwise the zero value, which the library reads as components.ModeSync.
// It is set on apply.Opts (OnRequest) and lifecycle.Fin (finishEngine), the same detector the
// plugin's other observe-mode branches use (cortex#2280 item 6).
func componentsModeFor(pctx *pipeline.Context) cgcomponents.Mode {
	if pctx.Observing() {
		return cgcomponents.ModeObserve
	}
	return ""
}

// windowsConfig says where the plugin learns a model's context window. The engine needs it for
// every fraction-of-window trigger — cache_aware_summarizer's shipped 0.9 among them — and
// declines any such trigger unless the window is EXACT (Trigger.FracResolvable). Before this
// existed the plugin passed no window at all, so those triggers could never fire in Cortex.
type windowsConfig struct {
	// ModelInfo is "litellm" (the LiteLLM public price/window map, fetched in the background
	// and cached) or "off" (no network; only Windows and the engine's built-in table, which is
	// never exact). Unset, it is "litellm" on a local install and "off" anywhere else, so a pod
	// does not fetch from the public internet unless its config asks: see buildWindows.
	ModelInfo string `json:"model_info"`
	// ModelInfoURL overrides the map's URL. Empty means the public map. Setting it with
	// ModelInfo unset turns the map on everywhere: the operator pointed the plugin at one.
	ModelInfoURL string `json:"model_info_url"`
	// Windows maps a model id, as the request names it, to its window in tokens. Checked first,
	// and treated as exact: the operator wrote it for this model.
	Windows map[string]int `json:"windows"`
}

// fixedWindows is the operator's own table. Exact by construction.
type fixedWindows map[string]int

func (f fixedWindows) Window(_ context.Context, model string) (int, bool) {
	w, ok := f[strings.ToLower(strings.TrimSpace(model))]
	return w, ok && w > 0
}

func (f fixedWindows) WindowExact(ctx context.Context, model string) (int, bool, bool) {
	w, ok := f.Window(ctx, model)
	return w, ok, ok
}

// buildWindows returns the resolver chain: the operator's table, then the LiteLLM map when it is
// on (modelInfoOn), then the engine's built-in table as an inexact last resort.
func buildWindows(c windowsConfig, local bool) models.Resolver {
	chain := models.Chain{}
	if len(c.Windows) > 0 {
		f := make(fixedWindows, len(c.Windows))
		for k, v := range c.Windows {
			f[strings.ToLower(strings.TrimSpace(k))] = v
		}
		chain = append(chain, f)
	}
	if modelInfoOn(c, local) {
		// A standalone client on the plugin's model transport, so on a local install the fetch
		// ignores HTTPS_PROXY (which points at Cortex itself there) and is not routed back through
		// this proxy (modelTransport). The map refreshes in the background, so a lookup never waits
		// on the network; until the first fetch lands the chain falls through and the fraction
		// triggers decline, which is the safe direction.
		chain = append(chain, litellm.New(c.ModelInfoURL,
			&http.Client{Timeout: 30 * time.Second, Transport: modelTransport(local)}, 0))
	}
	return append(chain, models.DefaultStatic())
}

// modelInfoOn says whether the LiteLLM map is fetched. An explicit model_info wins: "off" turns it
// off, anything else on. Unset, a model_info_url turns it on, and otherwise it is on only on a
// local install: every pod fetching the public map on its first gated request (and again after
// every hot reload) is network egress a cluster operator did not ask for.
func modelInfoOn(c windowsConfig, local bool) bool {
	switch v := strings.TrimSpace(c.ModelInfo); {
	case v != "":
		return !strings.EqualFold(v, "off")
	case strings.TrimSpace(c.ModelInfoURL) != "":
		return true
	default:
		return local
	}
}

// windowFor resolves the request's model window. exact is false whenever the answer came from a
// guess, which keeps every fraction trigger declining rather than firing on it.
func (p *ContextGuru) windowFor(ctx context.Context, pctx *pipeline.Context) (window int, exact bool) {
	inf := pctx.Extensions.Inference
	if p.windows == nil || inf == nil || inf.Model == "" {
		return 0, false
	}
	w, ex, ok := models.ExactWindow(p.windows, ctx, inf.Model)
	if !ok {
		return 0, false
	}
	return w, ex
}

// compactionPointFor is apply.Opts.CompactionPoint and CompactionPointSource: C in provider-billed
// tokens, where the conversation's OWN compaction mechanism acts, resolved through the library's
// one entry point for the choice (lifecycle.CompactionSource.For) rather than a Cortex port of the
// proxy's compactionPointFor (cortex#2190 item 6; rossoctl/context-guru#1566 part 2).
//
// LOCAL INSTALL ONLY (context-guru#1629). A local install has one user, so it learns and reads two
// things. LearnStore is the plugin's store and Route names the provider and the wire, so the
// library may use a point it learned from the client's own compactions. finishEngine writes that
// point (lifecycle.Fin.Learn). The key is the library's own, so the read and the write cannot
// differ. UserSettings is true and Settings holds the ClaudeReader (re-reads at most every 5
// minutes).
//
// A hosted Cortex does neither. Its one store per process is shared by every user, so a learned
// point would mix their clients. It has no access to the user's settings file either. It keeps
// the assumed point. Bob's and Codex's settings are not read here.
//
// cp is the library's Point itself. The accountant gets its Window and CompactionPoint through
// accrec.ClientLimits(window, exact, cp), which needs the Point and not only its tokens: whether the
// point is an absolute number or a fraction of the window decides if an inexact window drops it.
func (p *ContextGuru) compactionPointFor(ctx context.Context, pctx *pipeline.Context, window int) (point int, source string, cp compactionpoint.Point) {
	inf := pctx.Extensions.Inference
	if inf == nil || inf.Model == "" {
		return 0, "", compactionpoint.Point{}
	}
	cl := agent.Identify(pctx.Headers)
	cp = p.compactionSource(pctx).For(ctx, cl, inf.Model, window)
	return cp.Tokens(window), string(cp.Source), cp
}

// requestWindowFor is what the accountant gets as RequestMeta.Window and CompactionPoint, plus the
// raw window and its exactness for the accountant.request event (model.context_window/
// .context_window_exact, §6.3, rossoctl/cortex#2631 part 1). The pricing rule is the library's
// accrec.ClientLimits, the one the context-guru proxy uses: only an exact window passes, an
// absolute point always passes, a fractional point passes only with an exact window, and a point
// at or past the window is dropped. ModelWindow/Exact carry window/exact UNCHANGED beside that --
// Window is 0 whenever exact is false (ClientLimits' own pricing-only zeroing), but the event
// attribute wants the raw figure even then. core/accounting cannot import context-guru
// (boundary_test.go), so it takes the numbers as they are.
func requestWindowFor(window int, exact bool, cp compactionpoint.Point) accounting.RequestWindow {
	w, point := accrec.ClientLimits(window, exact, cp)
	return accounting.RequestWindow{
		Window: w, CompactionPoint: point,
		ModelWindow: window, Exact: exact,
	}
}

// compactionSource is the library's CompactionSource for this request: the operator's window
// table and, on a local install only, the plugin's store for learned points and the user's Claude
// Code settings.
func (p *ContextGuru) compactionSource(pctx *pipeline.Context) lifecycle.CompactionSource {
	provider, _ := dialectFor(pctx.Path)
	src := lifecycle.CompactionSource{Operator: p.windows}
	if p.localInstall {
		src.LearnStore = p.store
		src.Route = lifecycle.LearnRoute(string(provider), pctx.Path)
	}
	if p.localInstall && p.claudeReader != nil {
		src.UserSettings = true
		src.Settings = compactionpoint.Settings{ClaudeReader: p.claudeReader}
	}
	return src
}

// newClaudeReader is the settings reader of a local install: the process env, the user's home and
// os.Open. The library does the reading, the file order and the 5-minute gate. It reads the env of
// the Cortex process, not of a Claude Code session.
func newClaudeReader() *compactionpoint.ClaudeReader {
	home, _ := os.UserHomeDir() // no home: the library reads env and managed files only
	return &compactionpoint.ClaudeReader{Getenv: os.Getenv, Home: home, Open: osOpen}
}

func osOpen(path string) (fs.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// cgLearn holds, on pctx, what finishEngine needs to learn the client's compaction point: whether
// this request is the client's own compaction, and the key under which the library stores it.
type cgLearn struct {
	compaction bool
	key        compactionpoint.LearnKey
}

const cgLearnStateKey = "context-guru-learn"

// noteLearn keeps the learn key and the compaction flag for finishEngine. body is the request as
// this plugin received it.
func (p *ContextGuru) noteLearn(pctx *pipeline.Context, body []byte) {
	inf := pctx.Extensions.Inference
	if !p.localInstall || inf == nil || inf.Model == "" {
		return
	}
	provider, _ := dialectFor(pctx.Path)
	key := compactionpoint.LearnKeyFor(agent.Identify(pctx.Headers), inf.Model, lifecycle.LearnRoute(string(provider), pctx.Path))
	pipeline.SetState(pctx, cgLearnStateKey, &cgLearn{compaction: agentall.IsClientCompaction(pctx.Headers, body), key: key})
}

// resolverPricer adapts Cortex's own rate table (pricing.Resolver, the card cortexDispatcher.Price
// already bills the keep-alive ping with) to the engine's modelinfo.Pricer, so
// lifecycle.RequestRates builds SelfRates and RatesFor from it. The tier flattening and the
// TokenRates shape are the library's (lifecycle.RatesOf); this is the one piece that is Cortex's
// own — naming where its rates come from (cortex#2190 item 6; rossoctl/context-guru#1566 part 2).
type resolverPricer struct {
	res      pricing.Resolver
	endpoint string
}

func (r resolverPricer) Price(_ context.Context, model string) (models.Price, bool) {
	if r.res == nil || model == "" {
		return models.Price{}, false
	}
	// Unflattened, via the optional RawResolver capability, so a long-context line survives as a
	// models.Price.Tiers entry instead of being resolved away at the base tier (Resolve's own
	// promptTotal=0 would otherwise silently halve a tiered model's rates for the component —
	// must-fix review on #2238). A Resolver without the capability falls back to the one flattened
	// tier, same as before this fix. Validity is rates.For(TierInput) below, same as before: a
	// stub Resolver (fixedResolver in dispatcher_test.go) reports no provenance of its own.
	rates := resolveRaw(r.res, r.endpoint, model)
	in, ok := rates.For(pricing.TierInput)
	if !ok {
		return models.Price{}, false
	}
	out, _ := rates.For(pricing.TierOutput)
	read, _ := rates.For(pricing.TierCacheRead)
	write, ok := rates.For(pricing.TierCacheWrite)
	if !ok {
		write = in
	}
	// CurrencyFor, not Resolve's own Provenance, which the raw path above intentionally does not
	// read: the two agree on the unit for one endpoint+model pair regardless (table.go's own rule,
	// "a multiplier cannot change it"). Without this, every call priced here defaulted to USD
	// (models.Price.Currency's own zero value), so a credits-billed endpoint's accountant.call and
	// acct.ops[].call events carried call.currency="usd" while the detached ledger (CallUSDCurrency,
	// which does read it) correctly kept "credits" -- CodeRabbit review on PR #2617.
	pr := models.Price{Input: in, Output: out, CacheRead: read, CacheWrite: write, Currency: r.res.CurrencyFor(r.endpoint, model)}
	return withTiers(pr, rates.Thresholds), true
}

// resolveRaw is res.Resolve, unflattened when the Resolver can (pricing.RawResolver); else the
// one tier Resolve itself would have picked at promptTotal=0 (the lowest, or the only, tier).
func resolveRaw(res pricing.Resolver, endpoint, model string) pricing.Rates {
	if raw, ok := res.(pricing.RawResolver); ok {
		rates, _ := raw.ResolveRaw(endpoint, model)
		return rates
	}
	rates, _ := res.Resolve(endpoint, model, 0)
	return rates
}

// withTiers copies pricing.Rates.Thresholds onto pr.Tiers, bounded by len(pr.Tiers) (the engine's
// fixed tier count). A threshold rate the table left unset (ContextThreshold.Set false) keeps its
// models.PriceTier field at 0, which modelinfo.Price.At already reads as "use the base rate" —
// the same fallback ContextThreshold's own doc states for an unset tier.
func withTiers(pr models.Price, thresholds []pricing.ContextThreshold) models.Price {
	for i := range thresholds {
		if i >= len(pr.Tiers) {
			break
		}
		th := thresholds[i]
		pr.Tiers[i].AbovePromptTokens = int64(th.AbovePromptTokens)
		if th.Set[pricing.TierInput] {
			pr.Tiers[i].Input = th.Rate[pricing.TierInput]
		}
		if th.Set[pricing.TierOutput] {
			pr.Tiers[i].Output = th.Rate[pricing.TierOutput]
		}
		if th.Set[pricing.TierCacheRead] {
			pr.Tiers[i].CacheRead = th.Rate[pricing.TierCacheRead]
		}
		if th.Set[pricing.TierCacheWrite] {
			pr.Tiers[i].CacheWrite = th.Rate[pricing.TierCacheWrite]
		}
	}
	return pr
}

// requestRatesFor is apply.Opts.SelfRates and RatesFor: the request's own model's rates, and a
// lookup by any named model, both from the same card the dashboard bills with
// (lifecycle.RequestRates). selfCtx and forCtx are the same context here: this plugin has only
// the one.
func (p *ContextGuru) requestRatesFor(ctx context.Context, pctx *pipeline.Context) (self cgcomponents.TokenRates, byModel func(string) cgcomponents.TokenRates) {
	inf := pctx.Extensions.Inference
	model := ""
	if inf != nil {
		model = inf.Model
	}
	pr := resolverPricer{res: p.rates, endpoint: pctx.Host}
	return lifecycle.RequestRates(ctx, ctx, pr, model)
}

// finishEngine runs context-guru's steps after a response (lifecycle.Finish), with the session and
// thread the engine used on this request's OnRequest (cgThread). The engine reads every one of
// them back under that pair (apply.Opts.ThreadOf's host contract), so OnFinish must write them
// under it too:
//
//   - It releases a cache-aware summary that the turn deferred
//     (offload.ResolveDeferredCacheAwareSummary). This plugin sets Ctx.PrefixAsk on Anthropic, and
//     without this call such a summary waits for the thread's next request or a fallback timer.
//     The caller runs stashSent first, because the summary's side call reads this turn's stashed
//     body.
//   - It runs the warm sweep's question, if the trigger registered one (offload.ResolveWarmQuestion).
//   - When the response has usage, it keeps the billed input for the next turn, under the session
//     and under the thread. The size trigger reads only the thread's figure
//     (Ctx.PrevBilledInputThread, Trigger.FracResolvable). Without it the trigger declines on
//     every turn, and cache_aware_summarizer never fires (#2130). Billed input is fresh + cache
//     read + cache write: the ruler a context window is stated in.
//
// lifecycleFinish is lifecycle.Finish, indirected so hostcheck_test.go can capture the real
// lifecycle.Fin this plugin builds below and run lifecycle.Fin.Check() against it (cortex#2323).
var lifecycleFinish = lifecycle.Finish

// touch is wired onto Fin.Touch, so lifecycle.Finish itself hands the finished request to the
// keep-alive, first, before Ledger and the rest (context-guru#1811: Cortex used to call
// p.keeper.Record on its own, after Finish returned, which left Fin.Touch unset and made
// lifecycle.Fin.Check() log a false "Touch unset" WARN even though the request did reach the
// keep-alive). A request the engine did not run on (no cgThread) still reaches the keep-alive:
// touch runs directly, and Finish does not, because there is nothing else here to finish.
func (p *ContextGuru) finishEngine(pctx *pipeline.Context, touch func()) {
	th := pipeline.GetState[cgThread](pctx, cgThreadStateKey)
	if th == nil {
		touch()
		return
	}
	var billed int64
	cacheRead := 0
	inf := pctx.Extensions.Inference
	if inf != nil {
		billed = lifecycle.BilledTokens(int64(inf.InputTokens), int64(inf.CacheReadTokens), int64(inf.CacheWriteTokens))
		cacheRead = inf.CacheReadTokens
	}
	// The request ratio the accountant priced this turn with, kept for the thread's next turn
	// (cortex#2280 item 5). 0, 0 when the accountant booked no figure for the request (no usage,
	// or a ratio out of range or capped): lifecycle.Finish then keeps the thread's last ratio.
	ratio, _ := accounting.RequestRatioOf(pctx)
	// Read back, not recomputed: componentsModeFor(pctx) would read pctx.Observing(), which is
	// always false here. OnFinish dispatches with no policy of its own (dispatchFinish does not set
	// pctx's currentPolicy), so a request actually running under on_error: observe would otherwise
	// silently report ModeSync to lifecycle.Finish too (cortex#2280 item 6, must-fix review).
	mode := cgcomponents.Mode("")
	if m := pipeline.GetState[cgMode](pctx, cgModeStateKey); m != nil {
		mode = m.mode
	}
	learn := pipeline.GetState[cgLearn](pctx, cgLearnStateKey)
	fin := lifecycle.Fin{
		Store:       p.store,
		Mode:        mode,
		Session:     th.session,
		ThreadID:    th.id,
		UsageOK:     inf != nil && pctx.StatusCode < 400 && billed > 0,
		Billed:      billed,
		RatioTokens: ratio.Tokens,
		RatioBytes:  ratio.Bytes,
		Forwarded:   pctx.StatusCode >= 200 && pctx.StatusCode < 300,
		CacheRead:   cacheRead,
		Touch:       touch,
	}
	// Learning also runs under on_error: observe. That is fine: what it learns is the client's own
	// compaction on a body that Cortex forwarded unchanged. It is not an effect of the discarded rewrite.
	if learn != nil {
		fin.Compaction, fin.Learn = learn.compaction, learn.key
	}
	lifecycleFinish(fin)
}
