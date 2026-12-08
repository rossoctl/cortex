package contentexport

import (
	"bytes"
	"net/http"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
)

// A stream the capture records as cut, which broke on an event's boundary (its body ends in
// "\n\n"), has a key cut short at a block's end replaced, as a body with no line end at its end
// already had.
func TestWrite_AStreamCutOnAnEventsBoundary(t *testing.T) {
	cut := testKey[:12]
	body := "event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"my token ` + cut + `"}}` + "\n\n"
	for _, c := range []struct {
		name string
		resp *pipeline.ResponseCapture
	}{
		{"truncated", &pipeline.ResponseCapture{Status: 200, Truncated: true, Body: []byte(body),
			Header: http.Header{"Content-Type": {"text/event-stream"}}}},
		{"incomplete", &pipeline.ResponseCapture{Status: 200, Incomplete: true, Body: []byte(body),
			Header: http.Header{"Content-Type": {"text/event-stream"}}}},
	} {
		a := withArchive(t, func(s *session.Store) { callResp(s, sessA, "r1", c.resp) })
		var out bytes.Buffer
		if _, err := Write(a, &out, Filter{Sessions: []string{sessA}, Identity: testConfig(t)}); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out.String(), cut[4:]) {
			t.Errorf("%s: the cut key stays: %s", c.name, out.String())
		}
	}
}
