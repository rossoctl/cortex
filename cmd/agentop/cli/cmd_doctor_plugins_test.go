package cli

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/cmd/agentop/checklist"
	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/pipeline"
)

// sseServer answers as evolve's MCP server does: a 200 event stream that stays open.
func sseServer(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/sse"
}

func doctorPlugins(t *testing.T, plugins string) string {
	t.Helper()
	env := newTestSetupEnv(t)
	writeTestConfig(t, env, "pipeline:\n  outbound:\n    plugins:\n"+plugins)
	var b bytes.Buffer
	checkPlugins(env, checklist.New(&b, false))
	return b.String()
}

func evolveEntry(endpoint, onError string) string {
	e := "      - name: evolve\n"
	if onError != "" {
		e += "        on_error: " + onError + "\n"
	}
	return e + "        config:\n          endpoint: " + endpoint + "\n"
}

// The doctor lists the config's outbound plugins, and says whether evolve's server answers.
func TestCheckPlugins_ListsThePluginsAndChecksEvolve(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	stopped := gone.URL + "/sse"
	gone.Close()
	notFound := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(notFound.Close)
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
	}))
	t.Cleanup(page.Close)

	for _, tc := range []struct {
		name, endpoint, want string
	}{
		{"evolve answers", sseServer(t), markLine("✓", "evolve") + "its server answers at "},
		{"nothing listens", stopped, markLine("!", "evolve") + "nothing listens at " + stopped},
		{"something else answers", notFound.URL + "/sse", "answers 404 Not Found, not as evolve's server"},
		{"a page answers", page.URL + "/sse", "answers, but not as evolve's server"},
	} {
		out := doctorPlugins(t, "      - name: inference-parser\n      - name: mcp-parser\n        on_error: \"off\"\n"+evolveEntry(tc.endpoint, ""))
		for _, w := range []string{"inference-parser, mcp-parser (off), evolve", tc.want} {
			if !strings.Contains(out, w) {
				t.Errorf("%s: doctor output lacks %q:\n%s", tc.name, w, out)
			}
		}
		if tc.name != "evolve answers" && !strings.Contains(out, "start evolve's server: "+evolveServerDocs) {
			t.Errorf("%s: no fix line:\n%s", tc.name, out)
		}
	}
}

// An evolve entry with no endpoint is checked at the plugin's default.
func TestCheckPlugins_ChecksTheDefaultEndpoint(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	prev := evolveDefaultEndpoint
	evolveDefaultEndpoint = gone.URL + "/sse"
	t.Cleanup(func() { evolveDefaultEndpoint = prev })
	gone.Close()
	if out := doctorPlugins(t, "      - name: evolve\n"); !strings.Contains(out, "nothing listens at "+evolveDefaultEndpoint) {
		t.Errorf("doctor output = %q, want the default endpoint checked", out)
	}
}

// An entry evolve refuses says so, without the endpoint's credentials, rather than checking a
// server it never reaches.
func TestCheckPlugins_SaysCortexRefusesTheEntry(t *testing.T) {
	prevLinked, prevCheck, prevDefault := evolveLinked, checkPlugin, evolveDefaultEndpoint
	const endpoint = "ftp://user:s3cret@127.0.0.1:1/sse?token=abc"
	checkPlugin = func(config.PluginEntry, pipeline.ListenerSupport) error {
		return fmt.Errorf("evolve config: endpoint must be an http(s) URL with a host, got %q", endpoint)
	}
	evolveDefaultEndpoint = "http://127.0.0.1:1/sse" // nothing listens, should the check not stop first
	t.Cleanup(func() { evolveLinked, checkPlugin, evolveDefaultEndpoint = prevLinked, prevCheck, prevDefault })
	for _, tc := range []struct {
		linked       bool
		config, want string
	}{
		{true, "endpoint: " + endpoint, "Cortex refuses this entry: evolve config: endpoint must be an http(s) URL with a host, got ftp://127.0.0.1:1/sse"},
		{false, "endpoint: " + endpoint, "its endpoint ftp://127.0.0.1:1/sse is not an http(s) URL"},
		{false, "endpoint: 123", "Cortex refuses this entry: its endpoint is not text"},
	} {
		evolveLinked = func() bool { return tc.linked }
		out := doctorPlugins(t, "      - name: evolve\n        config:\n          "+tc.config+"\n")
		if !strings.Contains(out, tc.want) || strings.Contains(out, "s3cret") || strings.Contains(out, "token") || strings.Contains(out, "listens") {
			t.Errorf("%s: doctor output = %q, want %q", tc.config, out, tc.want)
		}
	}
}

// An evolve entry that is off is not checked: the proxy does not run it.
func TestCheckPlugins_SkipsAnEvolveEntryThatIsOff(t *testing.T) {
	out := doctorPlugins(t, evolveEntry("http://127.0.0.1:1/sse", "off"))
	if !strings.Contains(out, "evolve (off)") || strings.Contains(out, "answers") {
		t.Errorf("doctor output = %q, want evolve listed as off and not checked", out)
	}
}

// An endpoint the proxy would refuse gets the fix for the config, and output never shows
// credentials from the URL.
func TestCheckPlugins_NamesABadEndpointAndHidesCredentials(t *testing.T) {
	out := doctorPlugins(t, evolveEntry("${EVOLVE_URL_UNSET}", ""))
	if !strings.Contains(out, "is not an http(s) URL with a host") || !strings.Contains(out, "remove endpoint from the evolve entry") {
		t.Errorf("an unexpanded endpoint: %s", out)
	}
	gone := httptest.NewServer(http.NotFoundHandler())
	secret := strings.Replace(gone.URL, "://", "://user:s3cret@", 1) + "/sse?token=abc"
	gone.Close()
	out = doctorPlugins(t, evolveEntry(secret, ""))
	if strings.Contains(out, "s3cret") || strings.Contains(out, "token") || !strings.Contains(out, "nothing listens at ") {
		t.Errorf("credentials or query shown, or no reason given: %s", out)
	}
}
