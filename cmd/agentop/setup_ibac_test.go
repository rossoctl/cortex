package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/core/config"
)

// ibacChainHead is the outbound chain of the built-in config (cmd/cortex/local.go)
// up to the context-guru comment block.
const ibacChainHead = praxisBase + `pipeline:
  outbound:
    plugins:
      - name: inference-parser
      - name: mcp-parser
      - name: a2a-parser
`

const ibacGuru = `      # context-guru compacts the request context before it reaches the LLM.
      # It rewrites the request body, so it stays after every body reader.
      - name: context-guru
        on_error: enforce
        config:
          engine:
            preset: xhigh
`

const ibacEntry = `      - name: ibac
        on_error: observe
        config:
          judge_endpoint: http://127.0.0.1:11434
          judge_model: granite4.2:8b
          judge_tool_calls: true
`

func TestEnableIBACText_InsertsBeforeContextGuru(t *testing.T) {
	out, changed, err := enableIBACText(ibacChainHead + ibacGuru)
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if want := ibacChainHead + ibacEntry + ibacGuru; out != want {
		t.Errorf("out =\n%s\nwant =\n%s", out, want)
	}
	loadText(t, out)
}

func TestEnableIBACText_KeepsAnExistingEntry(t *testing.T) {
	src := ibacChainHead + "      - name: ibac\n        on_error: off\n" + ibacGuru
	out, changed, err := enableIBACText(src)
	if err != nil || changed || out != src {
		t.Errorf("changed=%v err=%v out =\n%s", changed, err, out)
	}
}

func TestEnableIBACText_NoContextGuru(t *testing.T) {
	out, changed, err := enableIBACText(ibacChainHead)
	if err != nil || !changed || out != ibacChainHead+ibacEntry {
		t.Errorf("changed=%v err=%v out =\n%s", changed, err, out)
	}
}

func TestEnableIBAC_WritesAConfigThatLoads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	src := ibacChainHead + ibacGuru
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if changed, err := enableIBAC(path); err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if _, err := config.Load(path); err != nil {
		t.Errorf("config.Load: %v", err)
	}
	if got, err := os.ReadFile(path + ".before-agentop-migrate"); err != nil || string(got) != src {
		t.Errorf("previous config not kept (err %v):\n%s", err, got)
	}
	if got, _ := os.ReadFile(path); !strings.Contains(string(got), "- name: ibac\n") {
		t.Errorf("no ibac entry:\n%s", got)
	}
	if changed, err := enableIBAC(path); err != nil || changed {
		t.Errorf("second run: changed=%v err=%v", changed, err)
	}
}

func TestParseSetupFlags_IBAC(t *testing.T) {
	o, err := parseSetupFlags([]string{"--ibac"}, os.Stderr)
	if err != nil || !o.ibac {
		t.Errorf("err %v, ibac %v", err, o.ibac)
	}
}
