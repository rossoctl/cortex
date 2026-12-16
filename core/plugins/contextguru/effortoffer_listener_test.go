package contextguru

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rossoctl/context-guru/effortoffer"
	"github.com/rossoctl/context-guru/tooldefer"
	"github.com/tidwall/gjson"

	"github.com/rossoctl/cortex/core/listener/forwardproxy"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
)

// The effort offer on the real forward proxy. The unit tests in effortoffer_test.go
// set pctx.StatusCode and the resend reasons by hand. These run the plugin behind
// forwardproxy.Server, so resendIfAsked asks Resend, MaxResends limits the rounds, and OnFinish
// reads the status the listener set.

// listenerRoute sends every request to target and parses the model, as inference-parser and a
// route would. It runs before the context-guru plugin.
type listenerRoute struct{ target *url.URL }

func (listenerRoute) Name() string { return "listener-route" }
func (listenerRoute) Capabilities() pipeline.PluginCapabilities {
	return pipeline.PluginCapabilities{WritesDestination: true, Description: "test"}
}
func (r listenerRoute) OnRequest(_ context.Context, pctx *pipeline.Context) pipeline.Action {
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: gjson.GetBytes(pctx.Body, "model").String()}
	if err := pctx.Redirect(r.target); err != nil {
		panic(err)
	}
	return pipeline.Action{Type: pipeline.Continue}
}
func (listenerRoute) OnResponse(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}

// attempt is one request the upstream received.
type attempt struct {
	marker   bool
	deferred int
	beta     []string
}

// effortUpstream answers 400 to a request that carries the effort marker when refuseMarker is set,
// and to one that carries a deferred tool when refuseDefer is set. Otherwise it answers 200.
type effortUpstream struct {
	refuseMarker, refuseDefer bool
	// refuseWith, when set, runs after those two: a non-empty return is the message of a 400.
	refuseWith func(body []byte, a attempt) string

	mu   sync.Mutex
	seen []attempt
}

func (u *effortUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	a := attempt{marker: hasMarker(body), deferred: len(deferredTools(body)), beta: r.Header.Values("Anthropic-Beta")}
	u.mu.Lock()
	u.seen = append(u.seen, a)
	u.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	msg := ""
	switch {
	case u.refuseMarker && a.marker, u.refuseDefer && a.deferred > 0:
		msg = "refused"
	case u.refuseWith != nil:
		msg = u.refuseWith(body, a)
	}
	if msg != "" {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"`+msg+`"}}`)
		return
	}
	_, _ = io.WriteString(w, `{"id":"m1","type":"message","role":"assistant","model":"`+effortModel+
		`","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`)
}

func (u *effortUpstream) attempts() []attempt {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Clone(u.seen)
}

// recordSink hands each log record to a channel, so a test waits on the record, not on the clock.
type recordSink struct{ ch chan map[string]any }

func (s recordSink) Enabled(context.Context, slog.Level) bool { return true }
func (s recordSink) Handle(_ context.Context, r slog.Record) error {
	rec := map[string]any{"msg": r.Message}
	r.Attrs(func(a slog.Attr) bool { rec[a.Key] = a.Value.Any(); return true })
	if r.Message == "cg.effort_offer" {
		s.ch <- rec
	}
	return nil
}
func (s recordSink) WithAttrs([]slog.Attr) slog.Handler { return s }
func (s recordSink) WithGroup(string) slog.Handler      { return s }

func effortRecords(t *testing.T) chan map[string]any {
	t.Helper()
	ch := make(chan map[string]any, 16)
	old := slog.Default()
	slog.SetDefault(slog.New(recordSink{ch}))
	t.Cleanup(func() { slog.SetDefault(old) })
	return ch
}

// effortListener runs p behind a forward proxy that routes to upstream. It returns a function that
// posts body on one session through it and returns the status the client got, and the host of the
// upstream, which names the tool-deferral probe's route.
func effortListener(t *testing.T, p *ContextGuru, upstream http.Handler, clientBeta string) (post func(body []byte) int, upstreamHost string) {
	t.Helper()
	backend := httptest.NewServer(upstream)
	t.Cleanup(backend.Close)
	target, _ := url.Parse(backend.URL)
	pl, err := pipeline.New([]pipeline.Plugin{listenerRoute{target}, noReq{p}})
	if err != nil {
		t.Fatal(err)
	}
	store := session.New(5*time.Minute, 100, 0)
	t.Cleanup(store.Close)
	srv := &forwardproxy.Server{OutboundPipeline: pipeline.NewHolder(pl), Sessions: store, Client: http.DefaultClient}
	proxy := httptest.NewServer(srv.Handler())
	t.Cleanup(proxy.Close)
	purl, _ := url.Parse(proxy.URL)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(purl)}}
	return func(body []byte) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, "http://api.anthropic.example/v1/messages", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Context-Guru-Session", "listener-session")
		if clientBeta != "" {
			req.Header.Set("Anthropic-Beta", clientBeta)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}, target.Host
}

func nextEffortRecord(t *testing.T, ch chan map[string]any) map[string]any {
	t.Helper()
	select {
	case rec := <-ch:
		return rec
	case <-time.After(10 * time.Second): //timing:ok safety net: the wait ends on the record, not on this
		t.Fatal("no cg.effort_offer record")
		return nil
	}
}

// The upstream refuses the marker. The listener asks Resend after the 400, Resend takes the marker
// out, and the client sees only the 200. OnFinish reads the final status the listener set and flags
// the thread, so the next request of the thread carries no marker.
func TestEffortOfferListener_RefusedMarkerIsResentAndTheThreadStaysOff(t *testing.T) {
	recs := effortRecords(t)
	p := effortPlugin(t, true)
	up := &effortUpstream{refuseMarker: true}
	post, _ := effortListener(t, p, up, "claude-code-20250219")

	if got := post(effortBody(t, "yes")); got != http.StatusOK {
		t.Fatalf("the client got %d, want the 200 of the resent request", got)
	}
	got := up.attempts()
	want := []attempt{
		{marker: true, beta: []string{"claude-code-20250219," + effortoffer.Beta}},
		{marker: false, beta: []string{"claude-code-20250219"}},
	}
	if len(got) != 2 || !slices.EqualFunc(got, want, func(a, b attempt) bool {
		return a.marker == b.marker && a.deferred == b.deferred && slices.Equal(a.beta, b.beta)
	}) {
		t.Fatalf("upstream attempts = %+v, want %+v", got, want)
	}
	rec := nextEffortRecord(t, recs)
	if rec["resent"] != true || rec["refused_flagged"] != true || rec["final_status"] != int64(200) {
		t.Fatalf("record = %v: the effort resend was the last one and the final status is 200", rec)
	}

	// The same thread, a second answer: no marker.
	if got := post(effortBody(t, "yes")); got != http.StatusOK {
		t.Fatalf("second request: client got %d", got)
	}
	if all := up.attempts(); len(all) != 3 || all[2].marker || slices.Contains(all[2].beta, effortoffer.Beta) {
		t.Fatalf("second request attempts = %+v, want one with no marker", all[2:])
	}
}

// seedProbe gives deferral a passing probe verdict for the route, so no probe goes out.
func seedProbe(p *ContextGuru, host string) {
	for _, h := range []string{"api.anthropic.example", host} {
		p.defer_.prober.Seed(tooldefer.ProbeKey{Upstream: "http://" + h, Model: effortModel, Route: "/v1/messages"},
			tooldefer.Pass, time.Now())
	}
}

// A request with a marker and deferred tools, and an upstream that refuses the deferred body. One
// resend takes out both the marker and deferral (deferral's original), and the original is
// accepted: 2 attempts. Nobody can tell which of the two caused the 400, so the thread gets no
// refusal flag. Deferral keeps its own behavior: it turns off for the model.
func TestEffortOfferListener_MarkerAndDeferralRefusedOneCombinedResend(t *testing.T) {
	recs := effortRecords(t)
	p := effortDeferPlugin(t, "unused")
	up := &effortUpstream{refuseDefer: true}
	post, host := effortListener(t, p, up, "claude-code-20250219")
	seedProbe(p, host)

	if got := post(effortDeferBody(t)); got != http.StatusOK {
		t.Fatalf("the client got %d, want the 200 of the combined resend", got)
	}
	got := up.attempts()
	if len(got) != 2 {
		t.Fatalf("upstream attempts = %+v, want 2 (marker and deferral, then neither)", got)
	}
	if !got[0].marker || got[0].deferred == 0 || !slices.Contains(got[0].beta, "claude-code-20250219,"+effortoffer.Beta) {
		t.Fatalf("first attempt = %+v", got[0])
	}
	if got[1].marker || got[1].deferred != 0 || !slices.Equal(got[1].beta, []string{"claude-code-20250219"}) {
		t.Fatalf("second attempt = %+v, want no marker, no deferral and the client's own beta", got[1])
	}
	rec := nextEffortRecord(t, recs)
	if rec["resent"] != true || rec["combined_resend"] != true || rec["refused_flagged"] != false || rec["final_status"] != int64(200) {
		t.Fatalf("record = %v", rec)
	}
	if !p.defer_.gate.Broken("", effortModel) {
		t.Fatal("the original went through, but deferral stays on for the model")
	}
}

// The same request, and the original is refused too: its transcript names a tool that `tools`
// lacks. The combined resend used 1 of the 2 resends, so deferral's stub repair has the second:
// 3 attempts (marker and deferral, deferral's original, the original with a stub) and a 200. This
// is the sequence that two separate resends (marker out, then deferral out) lost.
func TestEffortOfferListener_CombinedResendLeavesARoundForTheStubRepair(t *testing.T) {
	recs := effortRecords(t)
	p := effortDeferPlugin(t, "unused")
	const gone = "mcp__gone__x"
	// The fake refuses the marker, and every deferred tool but the stub for `gone`. It refuses a body
	// whose `tools` lacks `gone`, with the error text deferral's repair reads. So the original is
	// refused, and the original with a stub is accepted.
	up := &effortUpstream{}
	up.refuseWith = func(body []byte, a attempt) string {
		if a.marker {
			return "refused"
		}
		for _, n := range deferredTools(body) {
			if n != gone {
				return "refused"
			}
		}
		for _, tl := range gjson.GetBytes(body, "tools").Array() {
			if tl.Get("name").String() == gone {
				return ""
			}
		}
		return "Tool reference '" + gone + "' not found in available tools"
	}
	post, host := effortListener(t, p, up, "")
	seedProbe(p, host)

	if got := post(effortDeferBody(t)); got != http.StatusOK {
		t.Fatalf("the client got %d, want the 200 of the stub repair", got)
	}
	got := up.attempts()
	if len(got) != 3 {
		t.Fatalf("upstream attempts = %+v, want 3", got)
	}
	if !got[0].marker || got[0].deferred == 0 {
		t.Fatalf("first attempt = %+v, want marker and deferral", got[0])
	}
	if got[1].marker || got[1].deferred != 0 {
		t.Fatalf("second attempt = %+v, want deferral's original", got[1])
	}
	if got[2].marker || got[2].deferred != 1 {
		t.Fatalf("third attempt = %+v, want the original with one deferred stub", got[2])
	}
	rec := nextEffortRecord(t, recs)
	if rec["combined_resend"] != true || rec["refused_flagged"] != false || rec["final_status"] != int64(200) {
		t.Fatalf("record = %v", rec)
	}
	if p.defer_.gate.Broken("", effortModel) {
		t.Fatal("a refusal that was not deferral's turned deferral off")
	}
}

// A request that the upstream refuses for another reason still gets one effort resend and no flag:
// the refusal of the request without the marker means the marker was not the cause.
func TestEffortOfferListener_RefusedAgainIsNotFlagged(t *testing.T) {
	recs := effortRecords(t)
	p := effortPlugin(t, true)
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"bad"}}`)
	})
	post, _ := effortListener(t, p, up, "")
	if got := post(effortBody(t, "yes")); got != http.StatusBadRequest {
		t.Fatalf("the client got %d, want the final 400", got)
	}
	rec := nextEffortRecord(t, recs)
	if rec["resent"] != true || rec["refused_flagged"] != false || rec["final_status"] != int64(400) {
		t.Fatalf("record = %v", rec)
	}
}
