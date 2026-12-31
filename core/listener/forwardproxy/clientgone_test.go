package forwardproxy

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
)

// goneProbe sends whether the client was gone when the stream's last frame reached it.
type goneProbe struct{ gone chan bool }

func (p *goneProbe) Name() string { return "gone-probe" }
func (p *goneProbe) Capabilities() pipeline.PluginCapabilities {
	return pipeline.PluginCapabilities{ReadsBody: true, ReadsResponseBody: true}
}
func (p *goneProbe) OnRequest(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}
func (p *goneProbe) OnResponse(context.Context, *pipeline.Context) pipeline.Action {
	return pipeline.Action{Type: pipeline.Continue}
}
func (p *goneProbe) OnResponseFrame(_ context.Context, pctx *pipeline.Context, _ []byte, last bool) pipeline.Action {
	if last {
		p.gone <- pctx.ClientGone()
	}
	return pipeline.Action{Type: pipeline.Continue}
}

func TestForwardProxy_StreamSaysWhetherTheClientHungUp(t *testing.T) {
	for _, hangUp := range []bool{true, false} {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"n\":1}\n\n")
			w.(http.Flusher).Flush()
			if hangUp {
				<-r.Context().Done() // held open until the proxy gives up on it
			}
		}))
		probe := &goneProbe{gone: make(chan bool, 1)}
		proxy, _ := failureProxy(t, nil, probe)

		ctx, cancel := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, up.URL, nil)
		c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(mustParseURL(proxy.URL))}}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if hangUp {
			if _, err := bufio.NewReader(resp.Body).ReadString('}'); err != nil {
				t.Fatal(err)
			}
			cancel()
		} else {
			_, _ = io.ReadAll(resp.Body)
		}
		if got := <-probe.gone; got != hangUp {
			t.Errorf("hung up %v: ClientGone() = %v", hangUp, got)
		}
		cancel()
		_ = resp.Body.Close()
		up.Close()
	}
}

// goneWriter is a client connection that has closed: every write fails.
type goneWriter struct{ http.ResponseWriter }

func (goneWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }
func (goneWriter) Flush()                    {}

func TestForwardProxy_AFailedWriteToTheClientMarksItGone(t *testing.T) {
	probe := &goneProbe{gone: make(chan bool, 1)}
	pipe, err := pipeline.New([]pipeline.Plugin{probe})
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{OutboundPipeline: pipeline.NewHolder(pipe), Sessions: session.New(5*time.Minute, 100, 0)}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader("data: {\"n\":1}\n\n")),
	}
	pctx := &pipeline.Context{Direction: pipeline.Outbound, Host: "gw.internal", Method: http.MethodPost, Path: "/v1/messages", ResponseHeaders: resp.Header}
	r := httptest.NewRequest(http.MethodPost, "http://gw.internal/v1/messages", nil)

	s.handleStreamingResponse(goneWriter{httptest.NewRecorder()}, r, resp, pctx)
	if !<-probe.gone {
		t.Error("a stream the client could not be written to did not mark the client gone")
	}
}
