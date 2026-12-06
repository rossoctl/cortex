package vmcontrol

import (
	"encoding/json"
	"io"
	"net/url"
	"sync"
	"time"
)

// Decision values recorded in Event.Decision: the ones a VM listener's own
// wrapper emits. A refusal's code (bad_request, destination_denied, …) is
// taken from the answer's X-Moca-Egress-Error and lands in Decision too. The
// rest of moca's set (credential_*, …) and the fields left empty here are not
// emitted yet.
const (
	DecisionTunnel       = "tunnel"
	DecisionForward      = "forward"
	DecisionAborted      = "aborted"
	DecisionConnCap      = "conn_cap"      // 429, the connection was never parsed
	DecisionRequestCap   = "request_cap"   // 429, the request went no further
	DecisionAuditDropped = "audit_dropped" // the async sink's own line: events lost to a full queue

	// Decisions Record derives from the outcome and its tunnel note (#2089).
	DecisionCredentialInjected = "credential_injected" // the tunnel's Outbound injected one
	DecisionCredentialRevoked  = "credential_revoked"  // 401, an earlier injection was revoked
)

// viaName is the fixed value of Event.Via.
const viaName = "moca-egress"

// Event is one audit record, in moca's shape (remote-worker/internal/egress
// audit.go): same fields, same JSON tags, so a reader built for moca-egress
// lines parses ours. Path carries no query string, fragment or userinfo (see
// RedactPath); Credential is a name, never a value.
type Event struct {
	Time       time.Time `json:"time"`
	Via        string    `json:"via"`
	VMID       string    `json:"vm_id"`
	SID        string    `json:"sid"`
	Sub        string    `json:"sub,omitempty"`
	Host       string    `json:"host"`
	DialAddr   string    `json:"dial_addr,omitempty"`
	Method     string    `json:"method"`
	Path       string    `json:"path,omitempty"`
	Status     int       `json:"status"`
	BytesUp    int64     `json:"bytes_up"`
	BytesDown  int64     `json:"bytes_down"`
	Credential string    `json:"credential,omitempty"`
	Decision   string    `json:"decision"`
	Dropped    uint64    `json:"dropped,omitempty"`
	Coalesced  uint64    `json:"coalesced,omitempty"`
}

// AuditSink receives audit events.
type AuditSink interface{ Emit(Event) }

// jsonSink writes one JSON line per event, synchronously. Wrap it in
// NewAsyncSink before handing it to a Registry: on a moca host the stdout is
// journald, which stalls, and a synchronous write would stall the proxy with
// it. The async layer stamps Time at Emit and drops (with an audit_dropped
// count) rather than block (#2089).
type jsonSink struct {
	mu  sync.Mutex
	enc *json.Encoder
}

// NewJSONSink returns a sink writing one JSON line per event to w. Via is
// forced to "moca-egress" and a zero Time is filled with the current UTC time.
// Write errors are ignored: auditing must not stall the proxy.
func NewJSONSink(w io.Writer) AuditSink {
	return &jsonSink{enc: json.NewEncoder(w)}
}

func (s *jsonSink) Emit(e Event) {
	e.Via = viaName
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.enc.Encode(e)
}

// RedactPath returns the escaped path of u and nothing else: no query,
// fragment or userinfo. An empty path or nil u yields "/".
func RedactPath(u *url.URL) string {
	if u == nil {
		return "/"
	}
	if p := u.EscapedPath(); p != "" {
		return p
	}
	return "/"
}
