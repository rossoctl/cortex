package sessionapi

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// request_body picks the request body an export writes; the export names the choice in its
// Cortex-Request-Body header and the labels answer in its requestBody field, absent meaning
// forwarded. A bad or repeated value is a 400 with a fixed message, never the caller's bytes.
func TestContentExport_RequestBodyParam(t *testing.T) {
	ts := contentExportServerWithLists(t, t.TempDir())
	for q, want := range map[string]string{"": "forwarded", "&request_body=": "forwarded",
		"&request_body=forwarded": "forwarded", "&request_body=original": "original", "&request_body=both": "both"} {
		resp, err := http.Get(ts.URL + "/v1/content-export?session=s1" + q)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || resp.Header.Get(requestBodyHeader) != want {
			t.Errorf("%q: %d, header %q", q, resp.StatusCode, resp.Header.Get(requestBodyHeader))
		}
		code, body := getBody(t, ts.URL+"/v1/content-labels?session=s1"+q)
		var res struct{ RequestBody string }
		if code != http.StatusOK || json.Unmarshal(body, &res) != nil || res.RequestBody != want {
			t.Errorf("labels %q: %d %s", q, code, body)
		}
	}
	for _, q := range []string{"&request_body=Original", "&request_body=both&request_body=both", "&request_body=%3Cb%3Ezz9q"} {
		for _, path := range []string{"/v1/content-export", "/v1/content-labels"} {
			code, body := getBody(t, ts.URL+path+"?session=s1"+q)
			if code != http.StatusBadRequest || len(body) == 0 || containsAny(string(body), "zz9q", "Original") {
				t.Errorf("%s %q: %d %s", path, q, code, body)
			}
		}
	}
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
