package tlsbridge

import (
	"net/http"
	"net/url"
	"testing"
)

func TestUpstreamClient_WithProxy(t *testing.T) {
	want := &url.URL{Scheme: "http", Host: "parent.test:3128"}
	calls := 0
	c, err := NewUpstreamClient(nil, false, WithProxy(func(*http.Request) (*url.URL, error) {
		calls++
		return want, nil
	}))
	if err != nil {
		t.Fatalf("NewUpstreamClient: %v", err)
	}
	tr := c.Transport.(*http.Transport)
	if tr.Proxy == nil {
		t.Fatal("Transport.Proxy is nil, want the given func")
	}
	got, err := tr.Proxy(&http.Request{URL: &url.URL{Scheme: "https", Host: "example.test"}})
	if err != nil || got != want || calls != 1 {
		t.Fatalf("Transport.Proxy = %v, %v (calls %d), want the given func's answer", got, err, calls)
	}
}

func TestUpstreamClient_NoProxyByDefault(t *testing.T) {
	c, err := NewUpstreamClient(nil, false)
	if err != nil {
		t.Fatalf("NewUpstreamClient: %v", err)
	}
	if c.Transport.(*http.Transport).Proxy != nil {
		t.Fatal("Transport.Proxy is set by default, want nil")
	}
}
