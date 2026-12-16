package forwardproxy

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/plugins/plugintesting"
	"github.com/rossoctl/cortex/core/session"
)

// Under listener.responses_websockets: decline, a WebSocket upgrade on a Responses API
// path is answered 426 by the proxy, which Codex reads as "use HTTPS" and follows at
// once. See declineResponsesWebSocket. Under forward the upgrade is forwarded and
// spliced like any WebSocket (#1488); upgradestripped_test.go and websocket_test.go
// cover that side, and websocket_test.go covers parse.

// declineHarness is a forward proxy in front of an origin that counts what reaches it.
type declineHarness struct {
	store   *session.Store
	client  *http.Client
	origin  *httptest.Server
	reached atomic.Int32
	// host is the name requests address the origin by.
	host string
}

// newDeclineHarness builds the proxy in decline mode, in front of an origin
// addressed as chatgpt.com.
func newDeclineHarness(t *testing.T, plugins ...pipeline.Plugin) *declineHarness {
	return newDeclineHarnessWith(t, config.ResponsesWebSocketsDecline, plugins...)
}

func newDeclineHarnessWith(t *testing.T, mode string, plugins ...pipeline.Plugin) *declineHarness {
	return newDeclineHarnessAt(t, "chatgpt.com", mode, plugins...)
}

// newDeclineHarnessAt addresses the origin as host: requests name host and its port,
// and the proxy's own client dials the local test server whatever host it was asked
// for, so the host the decline judges is the one the request really names.
func newDeclineHarnessAt(t *testing.T, host string, mode string, plugins ...pipeline.Plugin) *declineHarness {
	t.Helper()
	h := &declineHarness{store: session.New(5*time.Minute, 100, 0), host: host}
	t.Cleanup(h.store.Close)
	h.origin = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.reached.Add(1)
		// What chatgpt.com answers a bare GET on its Responses endpoint.
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = io.WriteString(w, `{"detail":"Method Not Allowed"}`)
	}))
	t.Cleanup(h.origin.Close)

	p, err := plugintesting.BuildPipeline(plugins)
	if err != nil {
		t.Fatal(err)
	}
	originAddr := h.origin.Listener.Addr().String()
	srv := &Server{
		OutboundPipeline: pipeline.NewHolder(p),
		Sessions:         h.store,
		Client: &http.Client{Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, originAddr)
			},
		}},
		ResponsesWebSockets: mode,
	}
	proxy := httptest.NewServer(srv.Handler())
	t.Cleanup(proxy.Close)
	pu, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	h.client = &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}}
	return h
}

func (h *declineHarness) do(t *testing.T, method, path string, header http.Header) (*http.Response, string) {
	t.Helper()
	_, port, _ := net.SplitHostPort(h.origin.Listener.Addr().String())
	req, err := http.NewRequest(method, "http://"+net.JoinHostPort(h.host, port)+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

// The headers Codex's tungstenite client sends on the handshake, less auth.
func websocketHeaders() http.Header {
	return http.Header{
		"Upgrade":               {"websocket"},
		"Connection":            {"Upgrade"},
		"Sec-Websocket-Version": {"13"},
		"Sec-Websocket-Key":     {"dGhlIHNhbXBsZSBub25jZQ=="},
		"Openai-Beta":           {"responses_websockets=2026-02-06"},
	}
}

func TestForwardProxy_ResponsesWebSocketIsDeclinedWith426(t *testing.T) {
	h := newDeclineHarness(t)
	resp, body := h.do(t, http.MethodGet, "/backend-api/codex/responses", websocketHeaders())

	if resp.StatusCode != http.StatusUpgradeRequired {
		t.Fatalf("status = %d, want 426", resp.StatusCode)
	}
	if body != declinedUpgradeBody {
		t.Errorf("body = %q, want %q", body, declinedUpgradeBody)
	}
	// The point of answering locally: the origin's answer is already known.
	if n := h.reached.Load(); n != 0 {
		t.Errorf("the origin was contacted %d time(s); a declined upgrade must not reach it", n)
	}

	v := h.store.View(session.DefaultSessionID)
	if v == nil || len(v.Events) != 2 {
		t.Fatalf("want a request and a response row, got %+v", v)
	}
	req, res := v.Events[0], v.Events[1]
	if req.Phase != pipeline.SessionRequest || req.UpgradeStripped != "websocket" {
		t.Errorf("request row: phase=%v upgradeStripped=%q, want request/websocket", req.Phase, req.UpgradeStripped)
	}
	if res.Phase != pipeline.SessionResponse || res.StatusCode != http.StatusUpgradeRequired {
		t.Errorf("response row: phase=%v status=%d, want response/426", res.Phase, res.StatusCode)
	}
	if res.Error == nil || res.Error.Kind != "upgrade_declined" {
		t.Errorf("response row error = %+v, want kind upgrade_declined", res.Error)
	}
	if req.RequestID == "" || req.RequestID != res.RequestID {
		t.Errorf("rows do not pair: request %q, response %q", req.RequestID, res.RequestID)
	}
}

// Forward mode leaves the upgrade to the origin: it is reached, and an origin that
// declines the upgrade with its own 405 is what the client gets, not a 426.
func TestForwardProxy_ForwardMode_LeavesTheUpgradeToTheOrigin(t *testing.T) {
	h := newDeclineHarnessWith(t, config.ResponsesWebSocketsForward)
	resp, body := h.do(t, http.MethodGet, "/backend-api/codex/responses", websocketHeaders())

	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want the origin's 405", resp.StatusCode)
	}
	if body != `{"detail":"Method Not Allowed"}` {
		t.Errorf("body = %q, want the origin's", body)
	}
	if n := h.reached.Load(); n != 1 {
		t.Errorf("origin reached %d time(s), want 1", n)
	}
	v := h.store.View(session.DefaultSessionID)
	if v == nil {
		t.Fatal("no events recorded")
	}
	for _, ev := range v.Events {
		if ev.Error != nil && ev.Error.Kind == "upgrade_declined" {
			t.Errorf("a row says upgrade_declined in forward mode: %+v", ev)
		}
	}
}

// The public API's path is declined too: the predicate is the Responses suffix
// inference-parser reads, not Codex's one URL.
func TestForwardProxy_PublicResponsesPathIsDeclinedToo(t *testing.T) {
	h := newDeclineHarness(t)
	resp, _ := h.do(t, http.MethodGet, "/v1/responses", websocketHeaders())
	if resp.StatusCode != http.StatusUpgradeRequired {
		t.Fatalf("status = %d, want 426", resp.StatusCode)
	}
}

// Everything outside the shape keeps today's behaviour: the strip, and the origin's
// own answer. 426 means "use HTTPS" only to Responses clients, so a WebSocket on any
// other path, or a request that is not an upgrade, must still reach the origin.
func TestForwardProxy_OnlyResponsesWebSocketsAreDeclined(t *testing.T) {
	upgradeTo := func(proto string) http.Header {
		h := websocketHeaders()
		h.Set("Upgrade", proto)
		return h
	}
	cases := []struct {
		name   string
		method string
		path   string
		header http.Header
	}{
		{"websocket on another path", http.MethodGet, "/socket", websocketHeaders()},
		{"websocket on a path merely containing responses", http.MethodGet, "/responses/stream", websocketHeaders()},
		{"plain GET on the Responses path", http.MethodGet, "/backend-api/codex/responses", nil},
		{"POST on the Responses path", http.MethodPost, "/backend-api/codex/responses", nil},
		{"upgrade to another protocol", http.MethodGet, "/backend-api/codex/responses", upgradeTo("h2c")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newDeclineHarness(t)
			resp, _ := h.do(t, tc.method, tc.path, tc.header)
			if resp.StatusCode != http.StatusMethodNotAllowed {
				t.Errorf("status = %d, want the origin's 405", resp.StatusCode)
			}
			if n := h.reached.Load(); n != 1 {
				t.Errorf("origin reached %d time(s), want 1", n)
			}
		})
	}
}

// OpenAI's own hosts are declined; any other host is forwarded and gets its origin's
// answer, since what a 426 means is only known for Codex against OpenAI.
func TestForwardProxy_OnlyOpenAIHostsAreDeclined(t *testing.T) {
	cases := []struct {
		host    string
		decline bool
	}{
		{"chatgpt.com", true},
		{"api.openai.com", true},
		{"ChatGPT.com", true},
		{"litellm.internal.example", false},
		{"opencode.ai", false},
		{"chatgpt.com.evil.example", false},
		{"eu.api.openai.com", false},
	}
	for _, tc := range cases {
		t.Run(tc.host, func(t *testing.T) {
			h := newDeclineHarnessAt(t, tc.host, config.ResponsesWebSocketsDecline)
			resp, _ := h.do(t, http.MethodGet, "/v1/responses", websocketHeaders())
			if tc.decline {
				if resp.StatusCode != http.StatusUpgradeRequired || h.reached.Load() != 0 {
					t.Errorf("status = %d, origin reached %d times; want 426 and no contact", resp.StatusCode, h.reached.Load())
				}
				return
			}
			if resp.StatusCode != http.StatusMethodNotAllowed || h.reached.Load() != 1 {
				t.Errorf("status = %d, origin reached %d times; want the origin's own 405", resp.StatusCode, h.reached.Load())
			}
		})
	}
}

func TestIsOpenAIResponsesHost(t *testing.T) {
	for authority, want := range map[string]bool{
		"chatgpt.com":        true,
		"chatgpt.com:443":    true,
		"chatgpt.com.":       true,
		"API.OPENAI.COM":     true,
		"api.openai.com:443": true,
		"openai.com":         false,
		"ab.chatgpt.com":     false,
		"127.0.0.1:8443":     false,
		"":                   false,
	} {
		if got := isOpenAIResponsesHost(authority); got != want {
			t.Errorf("isOpenAIResponsesHost(%q) = %v, want %v", authority, got, want)
		}
	}
}

// The Upgrade token is case-insensitive (RFC 9110 §7.8), and Codex is not the only
// client that might capitalise it.
func TestForwardProxy_WebSocketTokenMatchesCaseInsensitively(t *testing.T) {
	h := newDeclineHarness(t)
	hdr := websocketHeaders()
	hdr.Set("Upgrade", "WebSocket")
	resp, _ := h.do(t, http.MethodGet, "/backend-api/codex/responses", hdr)
	if resp.StatusCode != http.StatusUpgradeRequired {
		t.Fatalf("status = %d, want 426", resp.StatusCode)
	}
}

// Upgrade on two lines is still one WebSocket request ("in a repeated header" in the
// table below), so it is declined — and the row has to name what was declined. The
// marker used to read the first line only, so this row said "h2c" was not forwarded
// beside a 426 that answered the websocket on the second line.
func TestForwardProxy_DeclinedUpgradeRecordsEveryUpgradeLine(t *testing.T) {
	h := newDeclineHarness(t)
	hdr := websocketHeaders()
	hdr["Upgrade"] = []string{"h2c", "websocket"}
	resp, _ := h.do(t, http.MethodGet, "/backend-api/codex/responses", hdr)
	if resp.StatusCode != http.StatusUpgradeRequired {
		t.Fatalf("status = %d, want 426", resp.StatusCode)
	}

	v := h.store.View(session.DefaultSessionID)
	if v == nil || len(v.Events) != 2 {
		t.Fatalf("want a request and a response row, got %+v", v)
	}
	if got := v.Events[0].UpgradeStripped; got != "h2c, websocket" {
		t.Errorf("request row upgradeStripped = %q, want both Upgrade lines, h2c, websocket", got)
	}
}

// Upgrade is a comma-separated list (RFC 9110 §7.8), possibly repeated, and websocket
// anywhere in it is a WebSocket request. Every case here carries the Connection:
// upgrade token the same section requires alongside it — see the Connection table
// below for what happens without it.
func TestUpgradesToWebSocket_ReadsTheTokenList(t *testing.T) {
	cases := []struct {
		name   string
		values []string
		want   bool
	}{
		{"bare", []string{"websocket"}, true},
		{"capitalised", []string{"WebSocket"}, true},
		{"first of a list", []string{"websocket, h2c"}, true},
		{"later in a list", []string{"h2c,  websocket"}, true},
		{"in a repeated header", []string{"h2c", "websocket"}, true},
		{"with a version", []string{"websocket/13"}, true},
		{"another protocol", []string{"h2c"}, false},
		{"a longer name", []string{"websockets"}, false},
		{"absent", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{"Connection": []string{"Upgrade"}}
			for _, v := range tc.values {
				h.Add("Upgrade", v)
			}
			if got := UpgradesToWebSocket(h); got != tc.want {
				t.Errorf("UpgradesToWebSocket(%q) = %v, want %v", tc.values, got, tc.want)
			}
		})
	}
}

// RFC 9110 §7.8: Upgrade is only an upgrade request when Connection lists the
// upgrade token, and a recipient ignores Upgrade otherwise — the check net/http's
// own upgradeType makes before ReverseProxy honours one.
//
// Not a formality here: stripForUpstream SETS the normalized Connection/Upgrade
// pair whenever the request is treated as an upgrade, so honouring a bare Upgrade
// would have this proxy synthesize a handshake the client never sent, and splice
// the origin's 101 onto a connection whose client is waiting for an ordinary
// response (#1549 review).
func TestUpgradesToWebSocket_RequiresTheConnectionToken(t *testing.T) {
	cases := []struct {
		name       string
		connection []string
		want       bool
	}{
		{"absent", nil, false},
		{"keep-alive only", []string{"keep-alive"}, false},
		{"close", []string{"close"}, false},
		{"upgrade", []string{"upgrade"}, true},
		{"in a list", []string{"keep-alive, Upgrade"}, true},
		{"in a repeated header", []string{"keep-alive", "upgrade"}, true},
		{"a longer token", []string{"upgrades"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{"Upgrade": []string{"websocket"}}
			for _, v := range tc.connection {
				h.Add("Connection", v)
			}
			if got := UpgradesToWebSocket(h); got != tc.want {
				t.Errorf("UpgradesToWebSocket(Connection=%q) = %v, want %v", tc.connection, got, tc.want)
			}
		})
	}
}

// A plugin's reject still wins: the decline runs after the pipeline, so a policy that
// refuses the request is not overridden by a 426 the client would then route around.
func TestForwardProxy_PluginRejectWinsOverTheDecline(t *testing.T) {
	h := newDeclineHarness(t, denyPlugin{})
	resp, _ := h.do(t, http.MethodGet, "/backend-api/codex/responses", websocketHeaders())
	if resp.StatusCode == http.StatusUpgradeRequired {
		t.Fatal("a denied request was answered 426; the plugin's reject must win")
	}
	if n := h.reached.Load(); n != 0 {
		t.Errorf("origin reached %d time(s) on a denied request", n)
	}
}

// The deferred Finisher dispatch must hear an allow with the status the client got.
// Left at zero, OutcomeFromContext reports OutcomeError, and lineage would label a
// clean, deliberate answer as a failure.
func TestForwardProxy_DeclineReportsAnAllowToFinishers(t *testing.T) {
	fin := &outcomeRecorder{}
	h := newDeclineHarness(t, fin)
	h.do(t, http.MethodGet, "/backend-api/codex/responses", websocketHeaders())

	got := fin.seen()
	if got.FinalAction != pipeline.OutcomeAllow || got.StatusCode != http.StatusUpgradeRequired {
		t.Errorf("outcome = %v/%d, want allow/426", got.FinalAction, got.StatusCode)
	}
}
