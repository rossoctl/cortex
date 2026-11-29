package contentexport

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/core/session"
)

// deviceID is a made-up Claude Code device id: 64 hex digits.
var deviceID = strings.Repeat("3f9a0c7e", 8)

const accountUUID = "9b2e6d41-7c3a-4f58-a1e0-5d6c7b8a9f01"

// ccBody is a Claude Code request with its metadata.user_id, a JSON string, in a body with
// other fields around it.
func ccBody(sessionID string) string {
	uid, _ := json.Marshal(`{"device_id":"` + deviceID + `","account_uuid":"` + accountUUID + `","session_id":"` + sessionID + `"}`)
	return `{"model":"claude-x","metadata":{"user_id":` + string(uid) + `},"messages":[{"role":"user","content":"hi"}],"stream":true}`
}

func TestPseudonyms_ClaudeCodeUserID(t *testing.T) {
	ps := newPseudonyms()
	in := ccBody(sessA)
	out, n := ps.apply([]byte(in), sessA)
	if n != 1 || !json.Valid(out) {
		t.Fatalf("n = %d, valid %v: %s", n, json.Valid(out), out)
	}
	if bytes.Contains(out, []byte(deviceID)) || bytes.Contains(out, []byte(accountUUID)) {
		t.Errorf("an id survived: %s", out)
	}
	var b struct {
		Metadata struct {
			UserID string `json:"user_id"`
		}
	}
	_ = json.Unmarshal(out, &b)
	var uid map[string]string
	if err := json.Unmarshal([]byte(b.Metadata.UserID), &uid); err != nil {
		t.Fatalf("user_id is no longer a JSON object string: %q", b.Metadata.UserID)
	}
	if len(uid["device_id"]) != 64 || uid["account_uuid"] != "" || uid["session_id"] != sessA {
		t.Errorf("user_id = %v, want a 64-hex device, no account, the line's own session", uid)
	}
	// Everything outside the value is unchanged, byte for byte.
	pre, post := in[:strings.Index(in, `"user_id":`)+len(`"user_id":`)], in[strings.Index(in, `},"messages"`):]
	if !bytes.HasPrefix(out, []byte(pre)) || !bytes.HasSuffix(out, []byte(post)) {
		t.Errorf("bytes outside the value changed: %s", out)
	}
	// A session id that is not the line's is replaced too.
	out2, _ := ps.apply([]byte(ccBody(sessB)), sessA)
	if bytes.Contains(out2, []byte(sessB)) {
		t.Errorf("another session's id survived: %s", out2)
	}
}

func TestPseudonyms_SameRunSameNameOtherRunOther(t *testing.T) {
	a, b := newPseudonyms(), newPseudonyms()
	if a.of(deviceID) != a.of(deviceID) {
		t.Error("one run gave one id two pseudonyms")
	}
	if a.of(deviceID) == b.of(deviceID) {
		t.Error("two runs gave one id the same pseudonym")
	}
	if p := a.of(accountUUID); !uuidShape.MatchString(p) || p == accountUUID {
		t.Errorf("a UUID's pseudonym %q should keep a UUID's shape", p)
	}
}

func TestPseudonyms_LegacyAndOpenAIFields(t *testing.T) {
	ps := newPseudonyms()
	for _, in := range []string{
		`{"metadata":{"user_id":"user_` + deviceID + `_account_` + accountUUID + `_session_` + sessA + `"}}`,
		`{"model":"gpt-x","user":"user-8812-alice","messages":[]}`,
		`{"model":"gpt-x","input":"hi","safety_identifier":"hash-of-alice","prompt_cache_key":"alice-cache"}`,
	} {
		out, n := ps.apply([]byte(in), sessA)
		if n == 0 || !json.Valid(out) {
			t.Errorf("%s -> %s (n %d)", in, out, n)
		}
		for _, id := range []string{deviceID, accountUUID, "alice"} {
			if bytes.Contains(out, []byte(id)) {
				t.Errorf("%s -> %s: %q survived", in, out, id)
			}
		}
	}
	// Not a JSON object, or no id in it: unchanged.
	for _, in := range []string{`[1,2]`, `not json`, `{"model":"x","messages":[{"role":"user","content":"user"}]}`} {
		if out, n := ps.apply([]byte(in), sessA); n != 0 || string(out) != in {
			t.Errorf("%s changed: %s", in, out)
		}
	}
}

// Through the export: within one run both calls carry the same pseudonym, so they still group;
// a second run gives another. The raw export keeps the ids.
func TestWrite_UserIDsArePseudonymsPerRun(t *testing.T) {
	a := withArchive(t, func(s *session.Store) {
		call(s, sessA, "r1", ccBody(sessA), `{"content":[]}`)
		call(s, sessA, "r2", ccBody(sessA), `{"content":[]}`)
	})
	device := func(raw bool) []string {
		var out bytes.Buffer
		if _, err := Write(a, &out, Filter{Sessions: []string{sessA}, Raw: raw, Identity: testConfig(t)}); err != nil {
			t.Fatal(err)
		}
		var ds []string
		for _, l := range bytes.Split(bytes.TrimSpace(out.Bytes()), []byte("\n")) {
			var line struct {
				Request struct {
					Metadata struct {
						UserID string `json:"user_id"`
					}
				}
			}
			if err := json.Unmarshal(l, &line); err != nil {
				t.Fatal(err)
			}
			var uid map[string]string
			_ = json.Unmarshal([]byte(line.Request.Metadata.UserID), &uid)
			ds = append(ds, uid["device_id"])
		}
		return ds
	}
	run1, run2 := device(false), device(false)
	if len(run1) != 2 || run1[0] != run1[1] || run1[0] == deviceID {
		t.Errorf("run 1 devices = %v, want one pseudonym for both calls", run1)
	}
	if run2[0] == run1[0] {
		t.Errorf("two runs gave the same pseudonym %q", run1[0])
	}
	if raw := device(true); raw[0] != deviceID {
		t.Errorf("the raw export changed the device id: %v", raw)
	}
}
