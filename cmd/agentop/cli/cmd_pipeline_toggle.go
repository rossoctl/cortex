package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/rossoctl/cortex/cmd/agentop/apiclient"
	"github.com/rossoctl/cortex/cmd/agentop/edit"
	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/listener/forwardproxy"
	"github.com/rossoctl/cortex/core/listener/reverseproxy"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/plugins"
	"github.com/rossoctl/cortex/core/sessionapi"
)

// pluginCatalog is the plugins the Cortex at apiURL has, or, with no answer there, this
// cortex's own. A var, so tests can set it.
var pluginCatalog = func(apiURL string) []apiclient.PluginCatalogEntry {
	if apiURL != "" {
		ctx, cancel := context.WithTimeout(context.Background(), pipelineFetchTimeout)
		defer cancel()
		if c, err := apiclient.New(apiURL).GetPluginCatalog(ctx); err == nil {
			return c.Plugins
		}
	}
	var out []apiclient.PluginCatalogEntry
	if b, err := json.Marshal(sessionapi.PluginsCatalog()); err == nil {
		_ = json.Unmarshal(b, &out) // one wire shape, so this cannot fail
	}
	return out
}

// checkPlugin is plugins.Check. A var, so tests can set it.
var checkPlugin = plugins.Check

// runPipelineToggle is `cortex pipeline enable|disable <plugin>`.
func runPipelineToggle(action string, args []string, stdout, stderr io.Writer) int {
	cmd := "cortex pipeline " + action
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "the config to change, instead of the one Cortex runs with")
	var name string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		name, args = args[0], args[1:]
	}
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(stdout, portableUsageText(pipelineUsage))
		return 0
	} else if err != nil {
		return 2
	}
	rest := fs.Args()
	if name == "" && len(rest) > 0 {
		name, rest = rest[0], rest[1:]
	}
	if len(rest) > 0 {
		fmt.Fprintf(stderr, "%s: unexpected argument %q\n", cmd, rest[0])
		return 2
	}
	if name == "" {
		fmt.Fprintf(stderr, "%s: name the plugin, such as `%s evolve`; `cortex pipeline get` lists what runs\n",
			cmd, portableUsageText(cmd))
		return 2
	}

	// serverWriteTarget refuses praxis mode, which runs no outbound plugin.
	cfg, path, statsURL, err := serverWriteTarget(*configPath)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", cmd, err)
		return 1
	}
	apiURL := ""
	if statsURL != "" {
		apiURL = dialURL(cfg.Listener.SessionAPIAddr)
	}
	toggle, state := edit.DisablePlugin, "off"
	if action == "enable" {
		toggle, state = edit.EnablePlugin, "on"
	}
	catalog := pluginCatalog(apiURL)
	w := edit.ConfigWrite{
		Path: path, StatsURL: statsURL,
		Edit: func(src []byte) ([]byte, error) { return toggle(src, name, catalog) },
	}
	if statsURL == "" && action == "enable" {
		// No Cortex reloads the change to test it, so the plugin is configured here, or
		// the next start would fail on it.
		w.Verify = func(c *config.Config) error {
			chains := []struct {
				entries  []config.PluginEntry
				listener pipeline.ListenerSupport
			}{
				{c.Pipeline.Inbound.Plugins, reverseproxy.Support()},
				{c.Pipeline.Outbound.Plugins, forwardproxy.Support(c.MTLS != nil)},
			}
			for _, chain := range chains {
				for _, e := range chain.entries {
					if e.Name != name || e.OnError.Resolved() == pipeline.ErrorPolicyOff {
						continue
					}
					if err := checkPlugin(e, chain.listener); err != nil {
						return fmt.Errorf("%s cannot start with these settings (%v); add what it needs to its entry by hand "+
							"(see its page in docs/plugin-catalog.md)", name, err)
					}
				}
			}
			return nil
		}
	}
	res, err := writePluginConfig(context.Background(), w)
	r := writeReport{done: name + " is " + state + ".", unchanged: name + " is already " + state + "."}
	if action == "enable" && err == nil {
		if after, lerr := config.Load(path); lerr == nil && observed(after, name) {
			r.note = "It runs under on_error: observe, so it records what it would do and changes no request."
		}
	}
	return reportConfigWrite(stdout, stderr, cmd, path, statsURL, res, err, r)
}

// observed reports whether an entry named name runs under on_error: observe.
func observed(cfg *config.Config, name string) bool {
	for _, chain := range [][]config.PluginEntry{cfg.Pipeline.Inbound.Plugins, cfg.Pipeline.Outbound.Plugins} {
		for _, e := range chain {
			if e.Name == name && e.OnError.Resolved() == pipeline.ErrorPolicyObserve {
				return true
			}
		}
	}
	return false
}
