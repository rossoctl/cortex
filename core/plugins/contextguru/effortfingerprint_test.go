package contextguru

import (
	"context"
	"net/http"
	"testing"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/pipeline"
)

// The effort experiment and the Option B fingerprints (accountant#200) are on together. A main-session
// Claude Code request gets the effort guide (and, after an answered offer, the marker), and the cache
// strategy relabels its root cache_control to 1h. The accountant reads the client body with the guide
// (apply.AccountantClient) and the forwarded body without the marker (Run.Without). The envelope
// operations, with their fingerprints, are built from the same two views, so the sum check ties.
func TestEffortExperiment_WithFingerprintsAndA1hRelabelPassesTheSumCheck(t *testing.T) {
	withFingerprints(t, true)
	for _, c := range []struct{ answer, system string }{{"no", "array"}, {"yes", "array"}, {"no", "string"}, {"yes", "string"}} {
		answer := c.answer
		t.Run(c.answer+"/"+c.system, func(t *testing.T) {
			p := configured(t, `{`+offline+`},"engine":{"preset":"ultrahigh","effort_experiment":{"enabled":true},"cache":{"strategy":"1-hour-always"}}}`)
			if err := p.Init(context.Background()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
			h := accounting.New(accounting.Options{})
			t.Cleanup(func() { _ = h.Close() })
			pipe, err := pipeline.New([]pipeline.Plugin{noReq{p}}, pipeline.WithAccountant(h))
			if err != nil {
				t.Fatal(err)
			}
			body, err := sjson.SetBytes(guideBody(t, answer), "cache_control", map[string]any{"type": "ephemeral"})
			if err != nil {
				t.Fatal(err)
			}
			if c.system == "string" {
				// The guide turns a string system into an array: the envelope input must be the client body with it.
				body, _ = sjson.SetBytes(body, "system", "You are Claude Code.")
			}
			pctx := guidePctx(body, "g-fp-"+answer+c.system, http.Header{"User-Agent": {claudeCodeUA}})
			if act := pipe.Run(context.Background(), pctx); act.Type != pipeline.Continue {
				t.Fatalf("action = %v", act.Type)
			}
			// The premise: the guide, the marker (for "yes") and the 1h relabel are all on the forwarded body.
			if !hasGuide(pctx.Body) || hasMarker(pctx.Body) != (answer == "yes") {
				t.Fatalf("premise: guide %v, marker %v", hasGuide(pctx.Body), hasMarker(pctx.Body))
			}
			if got := gjson.GetBytes(pctx.Body, "cache_control.ttl").String(); got != "1h" {
				t.Fatalf("premise: the root cache_control was not relabelled to 1h (ttl %q): %s", got, pctx.Body)
			}
			pctx.StatusCode = http.StatusOK
			pctx.Extensions.Inference.InputTokens = 3
			pctx.Extensions.Inference.CacheWriteTokens = len(pctx.Body) / 4
			pctx.Extensions.Inference.CacheWrite1hTokens = len(pctx.Body) / 4
			res, ok := h.Compute(pctx)
			if !ok {
				t.Fatal("Compute returned no Result")
			}
			if d := sumCheck(res); d != "" {
				t.Fatalf("sum check failed: %s", d)
			}
			noSumFailure(t, res)
		})
	}
}
