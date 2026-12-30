package main

// fixturepipeline serves a plugin pipeline for the Pipeline pane. The plugins are
// stand-ins: they have the real plugins' names, body capabilities and dependencies, and
// do nothing.

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/sessionapi"
)

// FixturePlugin is one plugin in the outbound pipeline the Pipeline pane shows.
type FixturePlugin struct {
	Name              string `yaml:"name"`
	ReadsBody         bool   `yaml:"reads_body"`
	WritesRequestBody bool   `yaml:"writes_request_body"`
	// Requires and RequiresAny are the plugins this one needs earlier in the pipeline,
	// as the real plugin declares them: the Pipeline pane's DEPS column checks them.
	Requires    []string `yaml:"requires"`
	RequiresAny []string `yaml:"requires_any"`
	// Config is the plugin's running config, as /v1/pipeline serves it (keys redacted). The
	// inference-router's is what the SERVER columns and the S picker read. Invented: no
	// server in it is anyone's.
	Config map[string]any `yaml:"config"`
}

func (f FixturePlugin) capabilities() pipeline.PluginCapabilities {
	return pipeline.PluginCapabilities{ReadsBody: f.ReadsBody, WritesRequestBody: f.WritesRequestBody,
		Requires: f.Requires, RequiresAny: f.RequiresAny}
}

func (f FixturePlugin) catalogEntry() sessionapi.CatalogEntry {
	return sessionapi.CatalogEntry{Name: f.Name, Direction: "outbound", ReadsBody: f.ReadsBody,
		Requires: f.Requires, RequiresAny: f.RequiresAny}
}

type stubPlugin struct {
	name string
	caps pipeline.PluginCapabilities
}

func (p stubPlugin) Name() string                              { return p.name }
func (p stubPlugin) Capabilities() pipeline.PluginCapabilities { return p.caps }
func (stubPlugin) OnRequest(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}
func (stubPlugin) OnResponse(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}

// configuredStub is a stub plugin with a running config. A separate type, so a plugin with
// no config serves none, as before.
type configuredStub struct {
	stubPlugin
	raw json.RawMessage
}

func (p configuredStub) RawConfig() json.RawMessage { return p.raw }

// plugin is the stand-in the pipeline runs for f.
func (f FixturePlugin) plugin() (pipeline.Plugin, error) {
	stub := stubPlugin{f.Name, f.capabilities()}
	if f.Config == nil {
		return stub, nil
	}
	raw, err := json.Marshal(f.Config)
	if err != nil {
		return nil, fmt.Errorf("plugin %s config: %w", f.Name, err)
	}
	return configuredStub{stub, raw}, nil
}

// pipelineOptions returns the session API options that serve fs as the outbound
// pipeline, and fs and available as the catalog: a plugin in the catalog and not in
// the pipeline is one this Cortex has but does not run. None when fs is empty, as for
// the animated demo.
func pipelineOptions(fs, available []FixturePlugin) ([]sessionapi.Option, error) {
	if len(fs) == 0 {
		if len(available) > 0 {
			return nil, fmt.Errorf("available plugins need a pipeline")
		}
		return nil, nil
	}
	plugins := make([]pipeline.Plugin, 0, len(fs))
	catalog := make([]sessionapi.CatalogEntry, 0, len(fs)+len(available))
	for _, f := range fs {
		p, err := f.plugin()
		if err != nil {
			return nil, err
		}
		plugins = append(plugins, p)
		catalog = append(catalog, f.catalogEntry())
	}
	for _, f := range available {
		catalog = append(catalog, f.catalogEntry())
	}
	out, err := pipeline.New(plugins)
	if err != nil {
		return nil, err
	}
	in, err := pipeline.New(nil)
	if err != nil {
		return nil, err
	}
	return []sessionapi.Option{
		sessionapi.WithPipelines(pipeline.NewHolder(in), pipeline.NewHolder(out)),
		sessionapi.WithCatalog(func() []sessionapi.CatalogEntry { return catalog }),
	}, nil
}
