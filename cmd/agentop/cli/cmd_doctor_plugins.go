package cli

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rossoctl/cortex/cmd/agentop/checklist"
	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/listener/forwardproxy"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/plugins"
	"github.com/rossoctl/cortex/core/plugins/evolve/evolveconfig"
)

// evolveServerDocs is where the docs say how to start evolve's server, and evolveSettingsDocs
// where they list its settings.
const (
	evolveServerDocs   = "https://github.com/rossoctl/cortex/blob/main/docs/evolve-plugin.md#running-evolve-beside-cortex"
	evolveSettingsDocs = "https://github.com/rossoctl/cortex/blob/main/docs/evolve-plugin.md#configuration"
)

// evolveLinked reports whether this cortex has the evolve plugin, so the doctor can ask it
// whether it takes an entry's settings. A var, so tests can set it.
var evolveLinked = func() bool { return slices.Contains(plugins.RegisteredPlugins(), "evolve") }

// evolveDefaultEndpoint is the endpoint the evolve plugin uses when its entry sets none. A
// var, so tests can point it elsewhere.
var evolveDefaultEndpoint = evolveconfig.DefaultEndpoint

// checkPlugins draws the outbound plugins the config names and, for an evolve entry that is on,
// whether evolve's server answers. A config that does not load is the service step's to report.
func checkPlugins(env *setupEnv, ui *checklist.UI) {
	cfg, err := config.Load(env.configPath())
	if err != nil {
		return
	}
	entries := cfg.Pipeline.Outbound.Plugins
	if len(entries) == 0 {
		ui.Already("plugins", "no outbound plugins in the config")
		return
	}
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = entryName(e)
		if e.OnError == pipeline.ErrorPolicyOff {
			names[i] += " (off)"
		}
	}
	ui.Already("plugins", strings.Join(names, ", "))
	for _, e := range entries {
		if e.Name != "evolve" || e.OnError == pipeline.ErrorPolicyOff {
			continue
		}
		fix := "correct the evolve entry in " + env.tilde(env.configPath()) + "; its settings are listed at " + evolveSettingsDocs
		var c struct {
			Endpoint string `json:"endpoint"`
		}
		if len(e.Config) > 0 && json.Unmarshal(e.Config, &c) != nil {
			ui.Advise(e.Name, idPrefix(e)+"Cortex refuses this entry: its endpoint is not text", fix)
			continue
		}
		if c.Endpoint == "" {
			c.Endpoint = evolveDefaultEndpoint
		}
		u, err := url.Parse(c.Endpoint)
		shown := "it" // the endpoint, without credentials or query
		if err == nil {
			shown = shownURL(u)
		}
		if evolveLinked() {
			if err := checkPlugin(e, forwardproxy.Support(cfg.MTLS != nil)); err != nil {
				why := strings.NewReplacer(strconv.Quote(c.Endpoint), shown, c.Endpoint, shown).Replace(err.Error())
				ui.Advise(e.Name, idPrefix(e)+"Cortex refuses this entry: "+why, fix)
				continue
			}
		}
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			ui.Advise(e.Name, idPrefix(e)+"its endpoint "+shown+" is not an http(s) URL with a host",
				"remove endpoint from the evolve entry in "+env.tilde(env.configPath())+" to use "+evolveDefaultEndpoint+
					", or set it to your evolve server's SSE URL")
			continue
		}
		if why := evolveAnswers(u); why != "" {
			ui.Advise(e.Name, idPrefix(e)+why, "start evolve's server: "+evolveServerDocs)
		} else {
			ui.Done(e.Name, idPrefix(e)+"its server answers at "+shownURL(u), 0)
		}
	}
}

// entryName is an entry's name, and its id when it has one.
func entryName(e config.PluginEntry) string {
	if e.ID != "" {
		return e.Name + " " + e.ID
	}
	return e.Name
}

// idPrefix tells apart the rows of entries that share a name.
func idPrefix(e config.PluginEntry) string {
	if e.ID != "" {
		return e.ID + ": "
	}
	return ""
}

// shownURL is u without its credentials or query, as doctor output gets pasted into issues.
func shownURL(u *url.URL) string {
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
}

// evolveAnswers is "" when u answers as an SSE stream, as evolve's MCP server does, or else why
// not. It reads only the response headers: the stream itself never ends.
func evolveAnswers(u *url.URL) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "its endpoint " + shownURL(u) + " is not a URL"
	}
	tr := &http.Transport{Proxy: nil}
	defer tr.CloseIdleConnections()
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		return connectProblem(err) + " at " + shownURL(u)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return shownURL(u) + " answers " + resp.Status + ", not as evolve's server"
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		return shownURL(u) + " answers, but not as evolve's server"
	}
	return ""
}

// connectProblem says what went wrong on the way to an answer.
func connectProblem(err error) string {
	var unknown x509.UnknownAuthorityError
	var verify *tls.CertificateVerificationError
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return "nothing listens"
	case errors.Is(err, context.DeadlineExceeded):
		return "no answer within 2s"
	case errors.As(err, &verify), errors.As(err, &unknown):
		return "its certificate is not trusted"
	}
	// Only a dial error is quoted: other errors, such as a bad redirect, can carry a URL.
	var op *net.OpError
	if errors.As(err, &op) {
		return "no answer (" + op.Error() + ")"
	}
	return "no answer"
}
