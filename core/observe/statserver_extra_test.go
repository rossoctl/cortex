package observe

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rossoctl/cortex/core/auth"
	"github.com/rossoctl/cortex/core/config"
)

func statsBody(t *testing.T, opts ...Option) []byte {
	t.Helper()
	cfg := newTestConfig()
	s := NewStatServer(":0", func() *config.Config { return cfg }, func() *auth.Stats { return auth.NewStats() }, opts...)
	w := httptest.NewRecorder()
	s.server.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/stats", nil))
	b, _ := io.ReadAll(w.Result().Body)
	return b
}

func TestStatServer_ExtraStats(t *testing.T) {
	base := statsBody(t)
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(base, &doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc["ext_proc"]; ok {
		t.Fatalf("the base /stats body has an ext_proc key: %s", base)
	}
	extra := statsBody(t, WithExtraStats("ext_proc", func() map[string]uint64 {
		return map[string]uint64{"stamp_rejected": 3, "stamp_sessions_capped": 1}
	}))
	var got struct {
		ExtProc map[string]uint64 `json:"ext_proc"`
	}
	if err := json.Unmarshal(extra, &got); err != nil {
		t.Fatal(err)
	}
	if got.ExtProc["stamp_rejected"] != 3 || got.ExtProc["stamp_sessions_capped"] != 1 {
		t.Errorf("ext_proc %v, want stamp_rejected 3 and stamp_sessions_capped 1", got.ExtProc)
	}
	var withExtra map[string]json.RawMessage
	if err := json.Unmarshal(extra, &withExtra); err != nil {
		t.Fatal(err)
	}
	delete(withExtra, "ext_proc")
	if len(withExtra) != len(doc) {
		t.Errorf("the option changed the base keys: %d keys, want %d", len(withExtra), len(doc))
	}
	for k, v := range doc {
		if string(withExtra[k]) != string(v) {
			t.Errorf("key %s: %s, want %s", k, withExtra[k], v)
		}
	}
}

// Pins that the body without the option is the encoder's own output, byte for byte.
func TestStatServer_NoExtraStatsBodyUnchanged(t *testing.T) {
	want, _ := json.Marshal(auth.NewStats())
	if got := statsBody(t); string(got) != string(want)+"\n" {
		t.Errorf("/stats body\n got %s\nwant %s", got, want)
	}
}
