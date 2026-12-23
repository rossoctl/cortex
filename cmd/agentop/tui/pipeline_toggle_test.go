package tui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/rossoctl/cortex/cmd/agentop/apiclient"
)

const toggleFixtureCM = `apiVersion: v1
kind: ConfigMap
metadata:
  name: authbridge-config-email-agent
  namespace: team1
data:
  config.yaml: |
    pipeline:
      outbound:
        plugins:
          - name: inference-parser
          - name: mcp-parser
`

// toggleModel is a pod's Pipeline pane running inference-parser and mcp-parser, with evolve
// and ibac available, and the cursor on the row named at.
func toggleModel(t *testing.T, runner *editFakeRunner, at string) *model {
	t.Helper()
	m := newPickerModel(context.Background(), nil, nil)
	m.client = deadClient()
	m.editRunner = runner.run
	m.selectedNamespace, m.selectedPod = "team1", "email-agent"
	m.statusURL = "http://127.0.0.1:1" // never polled: the test stops at the apply
	m.pane = panePipeline
	m.pipeline = &apiclient.PipelineView{Outbound: []apiclient.PipelinePlugin{
		{Name: "inference-parser", Direction: "outbound", Position: 1},
		{Name: "mcp-parser", Direction: "outbound", Position: 2},
	}}
	m.catalog = &apiclient.PluginCatalog{Plugins: []apiclient.PluginCatalogEntry{
		{Name: "inference-parser"}, {Name: "mcp-parser"},
		{Name: "evolve", RequiresAny: []string{"inference-parser"}},
		{Name: "ibac", Fields: []apiclient.PluginFieldEntry{{Name: "judge_endpoint", Required: true}}},
	}}
	m.rebuildPipelineTable()
	for i, r := range m.pipelineTbl.Rows() {
		if r[2] == at {
			m.pipelineTbl.SetCursor(i)
			return m
		}
	}
	t.Fatalf("no row %q", at)
	return nil
}

// O turns the highlighted plugin off when it runs and on when it is available, as an edit
// that y applies, and says why when it cannot.
func TestPipelineToggle_ProposesTheChangeForY(t *testing.T) {
	tests := []struct {
		at, wantEdited, wantErr string
	}{
		{at: "mcp-parser", wantEdited: "      - name: mcp-parser\n        on_error: off\n"},
		{at: "evolve", wantEdited: "      - name: mcp-parser\n      - name: evolve\n"},
		{at: "ibac", wantErr: "ibac needs judge_endpoint"},
	}
	for _, tc := range tests {
		t.Run(tc.at, func(t *testing.T) {
			runner := &editFakeRunner{getResponse: []byte(toggleFixtureCM)}
			m := toggleModel(t, runner, tc.at)
			_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'O'}})
			if cmd == nil {
				t.Fatal("O started nothing")
			}
			m.Update(cmd())
			if tc.wantErr != "" {
				if m.editState.phase != editPhaseError || !strings.Contains(m.editState.err, tc.wantErr) {
					t.Fatalf("phase %v, err %q; want %q", m.editState.phase, m.editState.err, tc.wantErr)
				}
				return
			}
			if m.editState.phase != editPhaseDiff || !strings.HasSuffix(string(m.editState.editedRaw), tc.wantEdited) {
				t.Fatalf("phase %v, edited:\n%s", m.editState.phase, m.editState.editedRaw)
			}
			if _, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}}); cmd == nil {
				t.Fatal("y applied nothing")
			}
			cmd()
			if !strings.Contains(string(runner.applyManifest), strings.TrimPrefix(tc.wantEdited, "      - name: mcp-parser\n")) {
				t.Errorf("applied:\n%s", runner.applyManifest)
			}
		})
	}
}

// On this machine's Cortex, O on an available plugin whose entry is off takes on_error: off out
// of the config file, and a result from an earlier toggle is dropped.
func TestPipelineToggle_TurnsAnOffEntryBackOnInTheLocalFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	const off = "pipeline:\n  outbound:\n    plugins:\n      - name: inference-parser\n      - name: evolve\n        on_error: off\n"
	if err := os.WriteFile(path, []byte(off), 0o600); err != nil {
		t.Fatal(err)
	}
	stats := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"last_success": time.Now().Add(time.Hour)})
	}))
	defer stats.Close()

	m := newPickerModel(context.Background(), nil, nil)
	m.client = apiclient.New("http://127.0.0.1:47601")
	m.localEndpoint, m.localConfigPath, m.localStatsURL = "http://127.0.0.1:47601", path, stats.URL
	m.pane = panePipeline
	m.pipeline = &apiclient.PipelineView{Outbound: []apiclient.PipelinePlugin{{Name: "inference-parser", Direction: "outbound", Position: 1}}}
	m.catalog = &apiclient.PluginCatalog{Plugins: []apiclient.PluginCatalogEntry{
		{Name: "inference-parser"}, {Name: "evolve", RequiresAny: []string{"inference-parser"}},
	}}
	m.rebuildPipelineTable()
	m.pipelineTbl.SetCursor(len(m.pipelineTbl.Rows()) - 1) // evolve, under available

	// A toggle cancelled before its result lands is not taken for the next one.
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'O'}})
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	stale := cmd().(toggledMsg)
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'O'}})
	m.Update(stale)
	if m.editState.phase != editPhaseFetching {
		t.Fatalf("a cancelled toggle's result moved the edit to phase %v", m.editState.phase)
	}
	m.Update(cmd().(toggledMsg))
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	if applied := cmd().(genAppliedMsg); applied.Err != nil {
		t.Fatal(applied.Err)
	}
	if got, _ := os.ReadFile(path); string(got) != strings.TrimSuffix(off, "        on_error: off\n") {
		t.Errorf("config:\n%s", got)
	}
}
