package contentexport

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
)

// USER IDS IN A REQUEST BODY ARE REPLACED, NOT REDACTED, unless the export is raw. A client puts
// ids in its requests that link every request it makes to the person or the machine:
//   - Claude Code's metadata.user_id, a JSON string {"device_id":"<64 hex>","account_uuid":…,
//     "session_id":…} (or, in older versions, "user_<64 hex>_account_<uuid>_session_<uuid>"). Its
//     device_id is stable per machine, and account_uuid names the account;
//   - OpenAI's "user", "safety_identifier" and "prompt_cache_key", which a client sets per user.
//
// None is a secret, so redaction keeps them, and yet they would make two exports of one person
// linkable. Each is replaced with a pseudonym: an HMAC of the id under a key drawn at random for
// the export run. One run maps an id to one pseudonym, so a session's calls still group by it;
// two runs map it to different ones. The account is emptied. A session_id inside user_id is kept
// when it is the line's own session (headers.session_id carries it anyway), and replaced
// otherwise.

// pseudonyms replaces ids for one export run.
type pseudonyms struct {
	key []byte
	// idn redacts the identities in the content (identity.go) with this run's pseudonyms; nil
	// for a raw export.
	idn *identity
	// lab labels the lines (labels.go), raw ones too.
	lab *labeler
	// toolNames are the tool names redacted so far in this run (toolnames.go).
	toolNames map[string]namedTool
}

func newPseudonyms() *pseudonyms {
	k := make([]byte, 32)
	_, _ = rand.Read(k) // crypto/rand.Read does not fail on supported platforms
	return &pseudonyms{key: k}
}

// digest returns the full 64-hex-digit HMAC of s under the run's key: a fixed width, for the
// pseudonyms that take a fixed prefix of it (identity.go's user- and host- names). of keeps an
// id's shape instead, so it can be shorter than any prefix.
func (p *pseudonyms) digest(s string) string {
	m := hmac.New(sha256.New, p.key)
	m.Write([]byte(s))
	return hex.EncodeToString(m.Sum(nil))
}

// of returns id's pseudonym: hex of the same length as id where id is hex (a device id), else
// 32 hex digits. A UUID gets a UUID's shape, so a consumer that parses one still can.
func (p *pseudonyms) of(id string) string {
	h := p.digest(id) // 64 hex digits
	switch {
	case uuidShape.MatchString(id):
		return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
	case len(id) <= len(h) && strings.Trim(strings.ToLower(id), "0123456789abcdef") == "":
		return h[:len(id)]
	}
	return h[:32]
}

var uuidShape = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// legacyUserID is Claude Code's older metadata.user_id.
var legacyUserID = regexp.MustCompile(`^user_([0-9a-fA-F]+)_account_([0-9a-fA-F-]*)_session_([0-9a-fA-F-]+)$`)

// userID returns metadata.user_id's replacement, for a line of session sessionID.
func (p *pseudonyms) userID(v, sessionID string) string {
	session := func(s string) string {
		if s == "" || strings.EqualFold(s, sessionID) {
			return s
		}
		return p.of(s)
	}
	if m := legacyUserID.FindStringSubmatch(v); m != nil {
		return "user_" + p.of(m[1]) + "_account__session_" + session(m[3])
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(v), &obj); err == nil {
		for k, x := range obj {
			s, _ := x.(string)
			switch k {
			case "device_id":
				obj[k] = p.of(s)
			case "account_uuid", "account_id", "organization_uuid", "email":
				obj[k] = ""
			case "session_id":
				obj[k] = session(s)
			default:
				if s != "" {
					obj[k] = p.of(s) // an id this code does not know: replaced, not kept
				}
			}
		}
		b, err := json.Marshal(obj)
		if err == nil {
			return string(b)
		}
	}
	return p.of(v) // a shape this code does not know: one opaque pseudonym
}

// topLevelIDs are the request body's own fields that hold a per-user id.
var topLevelIDs = map[string]bool{"user": true, "safety_identifier": true, "prompt_cache_key": true}

// apply replaces the user ids in a request body, byte for byte elsewhere: only the string values
// change, each re-encoded as a JSON string, so the body stays valid JSON. A body that is not a
// JSON object is returned as it is. It returns how many ids it replaced.
func (p *pseudonyms) apply(body []byte, sessionID string) ([]byte, int) {
	edits := idSpans(body)
	if len(edits) == 0 {
		return body, 0
	}
	var b bytes.Buffer
	last := 0
	for _, e := range edits {
		var v string
		if json.Unmarshal(body[e.start:e.end], &v) != nil {
			continue
		}
		nv := p.of(v)
		if e.userID {
			nv = p.userID(v, sessionID)
		}
		enc, _ := json.Marshal(nv)
		b.Write(body[last:e.start])
		b.Write(enc)
		last = e.end
	}
	b.Write(body[last:])
	return b.Bytes(), len(edits)
}

// idSpan is the byte range of one id's JSON string value, quotes included.
type idSpan struct {
	start, end int
	userID     bool // metadata.user_id, else a top-level id
}

// idSpans finds the string values of metadata.user_id and of the top-level id fields, in order.
// It walks the top level and metadata only, with json.Decoder's offsets.
func idSpans(body []byte) []idSpan {
	dec := json.NewDecoder(bytes.NewReader(body))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil
	}
	var out []idSpan
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return out
		}
		key, _ := kt.(string)
		switch {
		case topLevelIDs[key]:
			if s, e, ok := stringValueAt(dec, body); ok {
				out = append(out, idSpan{start: s, end: e})
			}
		case key == "metadata":
			start := valueStart(body, int(dec.InputOffset()))
			if start < len(body) && body[start] == '{' {
				_, _ = dec.Token() // {
				for dec.More() {
					mk, err := dec.Token()
					if err != nil {
						return out
					}
					if name, _ := mk.(string); name == "user_id" {
						if s, e, ok := stringValueAt(dec, body); ok {
							out = append(out, idSpan{start: s, end: e, userID: true})
						}
						continue
					}
					if skipValue(dec) != nil {
						return out
					}
				}
				_, _ = dec.Token() // }
				continue
			}
			if skipValue(dec) != nil {
				return out
			}
		default:
			if skipValue(dec) != nil {
				return out
			}
		}
	}
	return out
}

// stringValueAt reads the next value; when it is a string, it returns its span in body.
func stringValueAt(dec *json.Decoder, body []byte) (int, int, bool) {
	start := valueStart(body, int(dec.InputOffset()))
	if start >= len(body) || body[start] != '"' {
		_ = skipValue(dec)
		return 0, 0, false
	}
	if _, err := dec.Token(); err != nil {
		return 0, 0, false
	}
	return start, int(dec.InputOffset()), true
}

// valueStart skips the blanks and the ":" after a key, to where its value starts.
func valueStart(body []byte, i int) int {
	for i < len(body) && (body[i] == ' ' || body[i] == '\t' || body[i] == '\n' || body[i] == '\r' || body[i] == ':') {
		i++
	}
	return i
}

// skipValue reads one whole value.
func skipValue(dec *json.Decoder) error {
	var v json.RawMessage
	return dec.Decode(&v)
}
