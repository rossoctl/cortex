package edit

import (
	"strings"
	"testing"

	"github.com/rossoctl/cortex/cmd/agentop/apiclient"
)

const toggleConfig = `pipeline:
  outbound:
    plugins:
      - name: inference-parser
      # context-guru compacts the request context.
      - name: context-guru
        on_error: enforce
        config:
          engine:
            preset: xhigh
      - name: evolve
        config:
          agents: [claude-code]
`

var withoutEvolve = strings.Split(toggleConfig, "      - name: evolve\n")[0]

var toggleCatalog = []apiclient.PluginCatalogEntry{
	{Name: "inference-parser"},
	{Name: "context-guru"},
	{Name: "evolve", RequiresAny: []string{"inference-parser"}},
	{Name: "litellm-budget-track", RequiresLater: []string{"inference-parser"}},
	{Name: "mcp-parser"},
	{Name: "guard", RequiresAny: []string{"inference-parser", "mcp-parser"}},
	{Name: "ibac", Fields: []apiclient.PluginFieldEntry{
		{Name: "judge_endpoint", Required: true},
		{Name: "judge_model", Required: true, Default: "granite"},
	}},
}

func TestTogglePlugin(t *testing.T) {
	tests := []struct {
		name    string
		src     string
		enable  bool
		plugin  string
		want    string // the result, or "" for src unchanged
		wantErr string
	}{
		{
			name: "off keeps the entry and its settings", plugin: "evolve",
			want: strings.Replace(toggleConfig, "      - name: evolve\n", "      - name: evolve\n        on_error: off\n", 1),
		},
		{
			name: "off notes the on_error it replaces", plugin: "context-guru",
			want: strings.Replace(toggleConfig, "on_error: enforce", "on_error: off  # was enforce", 1),
		},
		{
			name: "on puts back the on_error off noted", enable: true, plugin: "context-guru",
			src:  strings.Replace(toggleConfig, "on_error: enforce", "on_error: off  # was observe", 1),
			want: strings.Replace(toggleConfig, "on_error: enforce", "on_error: observe", 1),
		},
		{
			name: "on takes off back out", enable: true, plugin: "evolve",
			src:  strings.Replace(toggleConfig, "      - name: evolve\n", "      - name: evolve\n        on_error: off\n", 1),
			want: toggleConfig,
		},
		{name: "on when it runs", enable: true, plugin: "evolve"},
		{name: "off when it has no entry", plugin: "ibac"},
		{
			name: "on adds an entry at the end", enable: true, plugin: "evolve",
			src:  withoutEvolve,
			want: withoutEvolve + "      - name: evolve\n",
		},
		{
			name: "on puts a plugin ahead of one it needs later", enable: true, plugin: "litellm-budget-track",
			want: strings.Replace(toggleConfig, "      - name: inference-parser\n", "      - name: litellm-budget-track\n      - name: inference-parser\n", 1),
		},
		{
			name: "on refuses a required setting with no default", enable: true, plugin: "ibac",
			wantErr: "ibac needs judge_endpoint, which has no default;",
		},
		{name: "on refuses a plugin this Cortex lacks", enable: true, plugin: "nope", wantErr: `no plugin named "nope"`},
		{
			name: "on refuses a plugin whose need is off", enable: true, plugin: "evolve",
			src: strings.Replace(strings.Replace(toggleConfig, "      - name: evolve\n", "      - name: evolve\n        on_error: off\n", 1),
				"      - name: inference-parser\n", "      - name: inference-parser\n        on_error: off\n", 1),
			wantErr: "evolve needs inference-parser: turn inference-parser on first",
		},
		{
			name: "off refuses what a running plugin needs", plugin: "inference-parser",
			wantErr: "evolve needs inference-parser: turn evolve off first",
		},
		{
			name: "off does not blame a need that was already unmet", plugin: "context-guru",
			src: strings.Replace(toggleConfig, "      - name: inference-parser\n", "      - name: inference-parser\n        on_error: off\n", 1),
			want: strings.Replace(strings.Replace(toggleConfig, "      - name: inference-parser\n", "      - name: inference-parser\n        on_error: off\n", 1),
				"on_error: enforce", "on_error: off  # was enforce", 1),
		},
		{
			name: "off keeps the comment on on_error", plugin: "context-guru",
			src:  strings.Replace(toggleConfig, "on_error: enforce", "on_error: observe  # canary", 1),
			want: strings.Replace(toggleConfig, "on_error: enforce", "on_error: off  # was observe  # canary", 1),
		},
		{
			name: "on puts back the comment on on_error", enable: true, plugin: "context-guru",
			src:  strings.Replace(toggleConfig, "on_error: enforce", "on_error: off  # was observe  # canary", 1),
			want: strings.Replace(toggleConfig, "on_error: enforce", "on_error: observe  # canary", 1),
		},
		{
			name: "off refuses an on_error it cannot note", plugin: "context-guru",
			src:     strings.Replace(toggleConfig, "on_error: enforce", "on_error: ${POLICY}", 1),
			wantErr: `on_error is "${POLICY}"`,
		},
		{
			name: "on puts a plugin ahead of one that needs it", enable: true, plugin: "mcp-parser",
			src:  toggleConfig + "      - name: guard\n",
			want: toggleConfig + "      - name: mcp-parser\n      - name: guard\n",
		},
		{
			name: "on refuses an entry that would come back out of order", enable: true, plugin: "evolve",
			src:     "pipeline:\n  outbound:\n    plugins:\n      - name: evolve\n        on_error: off\n      - name: inference-parser\n",
			wantErr: "evolve would be out of order",
		},
		{
			name: "off does not blame an order problem that was already there", plugin: "mcp-parser",
			src:  "pipeline:\n  outbound:\n    plugins:\n      - name: mcp-parser\n      - name: evolve\n      - name: inference-parser\n",
			want: "pipeline:\n  outbound:\n    plugins:\n      - name: mcp-parser\n        on_error: off\n      - name: evolve\n      - name: inference-parser\n",
		},
		{
			name: "on keeps the comment on on_error: off", enable: true, plugin: "context-guru",
			src:  strings.Replace(toggleConfig, "on_error: enforce", "on_error: off  # canary", 1),
			want: strings.Replace(toggleConfig, "on_error: enforce", "# canary", 1),
		},
		{
			name: "off leaves slots cortex script added to it", plugin: "script",
			src:     toggleConfig + "      - name: script\n        config:\n          dir: thinking-fill\n",
			wantErr: "cortex script remove",
		},
		{
			name: "off writes an entry for the script slot Cortex adds", plugin: "script",
			want: toggleConfig + "      - name: script\n        on_error: off\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			src := tc.src
			if src == "" {
				src = toggleConfig
			}
			toggle := DisablePlugin
			if tc.enable {
				toggle = EnablePlugin
			}
			got, err := toggle([]byte(src), tc.plugin, toggleCatalog)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := tc.want
			if want == "" {
				want = src
			}
			if string(got) != want {
				t.Errorf("got:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}
