package contextguru

import (
	"context"
	"net/http"
	"testing"
)

// With no effort_experiment key, the effort experiment is off, and so is the host's part of it. This
// holds at the default config and at ultrahigh. The body goes upstream as it came (no guide, no
// marker), no effort beta is added, no Trace.Effort run starts, and the pipeline does not offer the
// host's opt-in (apply.Opts.EffortHostHandles = pipe.EffortOffer() && ...).
func TestEffortExperiment_OffWithNoKey(t *testing.T) {
	cc := http.Header{"User-Agent": {claudeCodeUA}}
	for _, c := range []struct{ name, engine string }{
		{"default config", ``},
		{"ultrahigh, no effort_experiment key", `,"engine":{"preset":"ultrahigh"}`},
		{"ultrahigh, empty effort_experiment", `,"engine":{"preset":"ultrahigh","effort_experiment":{}}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := configured(t, `{`+offline+`}`+c.engine+`}`)
			if err := p.Init(context.Background()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
			if p.pipe.EffortOffer() {
				t.Fatal("pipe.EffortOffer() is true with no effort_experiment key: EffortHostHandles would be set")
			}
			// An answered offer in a Claude Code main-session request: the case where the experiment
			// would act if it were on.
			pctx := guidePctx(guideBody(t, "yes"), "off-"+c.name, cc)
			invokeReq(p, pctx)
			if hasGuide(pctx.Body) {
				t.Fatal("an effort guide went in with the experiment off")
			}
			if hasMarker(pctx.Body) {
				t.Fatal("an effort marker went in with the experiment off")
			}
			if hasEffortBeta(pctx.Headers) || len(betaOf(pctx)) != 0 {
				t.Fatalf("an effort beta went in with the experiment off: %v", betaOf(pctx))
			}
			if effortRun(pctx) != nil {
				t.Fatal("an effort run started with the experiment off")
			}
		})
	}
}
