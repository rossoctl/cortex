package apiclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A non-default request body is asked for in request_body and must come back confirmed: a proxy
// from before the choice ignores the parameter and writes the forwarded body, so its answer is
// ErrRequestBodyUnsupported, for the export and for the labels. The default asks nothing and
// needs no confirmation, so it still works against that proxy.
func TestContentExport_RequestBodyIsConfirmed(t *testing.T) {
	var asked []string
	server := func(confirm bool) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rb := r.URL.Query().Get("request_body")
			asked = append(asked, rb)
			if confirm {
				if rb == "" {
					rb = "forwarded"
				}
				w.Header().Set(ContentExportRequestBodyHeader, rb)
			}
			if r.URL.Path == "/v1/content-labels" {
				w.Header().Set("Content-Type", "application/json")
				if confirm {
					_, _ = w.Write([]byte(`{"sessions":{},"requestBody":"` + rb + `"}`))
				} else {
					_, _ = w.Write([]byte(`{"sessions":{}}`))
				}
				return
			}
			_, _ = w.Write([]byte("{}\n"))
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	ctx := context.Background()
	old, cur := New(server(false).URL), New(server(true).URL)
	for _, rb := range []string{"", "forwarded"} {
		body, err := old.ContentExport(ctx, []string{"s1"}, "", false, rb)
		if err != nil {
			t.Fatalf("%q against an older proxy: %v", rb, err)
		}
		_, _ = io.Copy(io.Discard, body)
		_ = body.Close()
		if _, err := old.ContentLabels(ctx, nil, "", rb); err != nil {
			t.Fatalf("labels %q against an older proxy: %v", rb, err)
		}
	}
	if asked[0] != "" || asked[1] != "" || asked[2] != "" || asked[3] != "" {
		t.Errorf("the default sent request_body: %q", asked)
	}
	for _, rb := range []string{"original", "both"} {
		if _, err := old.ContentExport(ctx, []string{"s1"}, "", false, rb); !errors.Is(err, ErrRequestBodyUnsupported) {
			t.Errorf("%q against an older proxy: %v", rb, err)
		}
		if _, err := old.ContentLabels(ctx, nil, "", rb); !errors.Is(err, ErrRequestBodyUnsupported) {
			t.Errorf("labels %q against an older proxy: %v", rb, err)
		}
		body, err := cur.ContentExport(ctx, []string{"s1"}, "", false, rb)
		if err != nil {
			t.Fatalf("%q: %v", rb, err)
		}
		_ = body.Close()
		if res, err := cur.ContentLabels(ctx, nil, "", rb); err != nil || res.RequestBody != rb {
			t.Errorf("labels %q: %+v, %v", rb, res, err)
		}
		if got := asked[len(asked)-1]; got != rb {
			t.Errorf("asked for %q, sent %q", rb, got)
		}
	}
}
