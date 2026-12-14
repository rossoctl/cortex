package contextguru

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/core/accounting"
	"github.com/rossoctl/cortex/core/pipeline"
)

// context-guru v0.7.19 takes its own cg-skills lines out of the skills listing in every preset
// below ultrahigh (#1696). The removal is no saving, so the engine reports no operation for it.
// The accountant reads the client body without the same lines (apply.ClientForAccountant), and
// without that the library's sum check fails on the messages section and the request books no
// saving at all.

const cgSkillsLine = "cg-skills:effort-offer"

// cgSkillsBody is a Claude Code request: one system-reminder with the agent types above the skills
// listing (the same `- name: description` shape), two cg-skills and one skill of the user's.
func cgSkillsBody(t *testing.T) []byte {
	t.Helper()
	listing := "<system-reminder>\nAvailable agent types:\n\n- general-purpose: " + strings.Repeat("agent ", 20) + "\n</system-reminder>\n" +
		"<system-reminder>\nThe following skills are available for use with the Skill tool:\n\n" +
		"- " + cgSkillsLine + ": " + strings.Repeat("offer effort ", 40) + "\n" +
		"- cg-skills:other: " + strings.Repeat("other ", 30) + "\n" +
		"- update-config: " + strings.Repeat("config ", 40) + "\n</system-reminder>"
	b, err := json.Marshal(map[string]any{
		"model": "claude-sonnet-4-5", "max_tokens": 1024,
		"messages": []map[string]any{{"role": "user", "content": []map[string]any{
			{"type": "text", "text": listing}, {"type": "text", "text": "hi"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// runCGSkills runs the body through the plugin and the accountant at preset, with the cg_skills
// value (empty for the default), and returns the request.
func runCGSkills(t *testing.T, preset, cgSkills string) (*pipeline.Context, []byte) {
	t.Helper()
	eng := map[string]any{"preset": preset}
	if cgSkills != "" {
		eng["cg_skills"] = cgSkills
	}
	cfg, err := json.Marshal(map[string]any{"engine": eng})
	if err != nil {
		t.Fatal(err)
	}
	p := configured(t, string(cfg))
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
	in := cgSkillsBody(t)
	pctx := inferencePctx("/v1/messages", in)
	pctx.Extensions.Inference = &pipeline.InferenceExtension{Model: "claude-sonnet-4-5"}
	if act := pipe.Run(context.Background(), pctx); act.Type != pipeline.Continue {
		t.Fatalf("action = %v", act.Type)
	}
	pctx.StatusCode = http.StatusOK
	pctx.Extensions.Inference.InputTokens = 3
	pctx.Extensions.Inference.CacheWriteTokens = len(pctx.Body) / 4
	res, ok := h.Compute(pctx)
	if !ok {
		t.Fatal("Compute returned no Result")
	}
	noSumFailure(t, res)
	for _, o := range res.Ops {
		if s := o.Saved; s.Input+s.CacheWrite5m+s.CacheWrite1h+s.CacheRead > 0 {
			t.Errorf("op %s booked a saving for the cg-skills removal: %+v", o.Operator, s)
		}
	}
	return pctx, in
}

func TestCGSkills_RemovedBelowUltrahighAndTheAccountantStillTies(t *testing.T) {
	for _, preset := range []string{"conservative", "medium", "high", "xhigh"} {
		t.Run(preset, func(t *testing.T) {
			pctx, in := runCGSkills(t, preset, "")
			if strings.Contains(string(pctx.Body), cgSkillsLine) || strings.Contains(string(pctx.Body), "cg-skills:other") ||
				!strings.Contains(string(pctx.Body), "update-config") || !strings.Contains(string(pctx.Body), "general-purpose") {
				t.Fatalf("premise: both cg-skills lines must go, the user's skill and the agent types stay:\n%s", pctx.Body)
			}
			if !strings.Contains(string(pctx.ClientBody()), cgSkillsLine) || string(pctx.ClientBody()) != string(in) {
				t.Fatal("the client body must stay as the client sent it")
			}
		})
	}
}

func TestCGSkills_KeepLeavesTheListingAndTheAccountantTies(t *testing.T) {
	pctx, _ := runCGSkills(t, "xhigh", "keep")
	if !strings.Contains(string(pctx.Body), cgSkillsLine) {
		t.Fatal("cg_skills: keep must leave the cg-skills line")
	}
}

func TestCGSkills_UltrahighKeepsTheListing(t *testing.T) {
	pctx, _ := runCGSkills(t, "ultrahigh", "")
	if !strings.Contains(string(pctx.Body), cgSkillsLine) {
		t.Fatal("ultrahigh must keep the cg-skills line")
	}
}
