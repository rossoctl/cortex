package extproc

import (
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rossoctl/cortex/core/attribution"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
)

// defaultStampNewPerMinute is session.stamp_max_new_per_minute's default, for a Server built
// with StampMaxNewPerMinute 0.
const defaultStampNewPerMinute = 30

// stampState is a Server's stamp counters and its fixed one-minute window of new stamped
// sessions.
type stampState struct {
	rejected, capped atomic.Uint64

	mu          sync.Mutex
	windowStart time.Time
	admitted    map[string]struct{} // stamped ids admitted as new in this window
}

// StampStats is the stamp counters for /stats.
func (s *Server) StampStats() map[string]uint64 {
	return map[string]uint64{
		"stamp_rejected":        s.stamps.rejected.Load(),
		"stamp_sessions_capped": s.stamps.capped.Load(),
	}
}

// acceptStamp returns the session that the request's X-Cortex-Session stamp names, "" when
// it names none. A stamp is a claim that any process before the recorder can write: it
// names a session, never an identity. "" or "default" is no stamp. A value of the wrong
// shape counts in stamp_rejected, and a new session over the per-minute cap counts in
// stamp_sessions_capped. When it names one, it pins X-Cortex-Proc and X-Cortex-Chain-Session.
// name is X-Cortex-Session as session.id_headers lists it.
func (s *Server) acceptStamp(pctx *pipeline.Context, name string) string {
	id := pctx.Headers.Get(attribution.HeaderSession)
	if id == "" || id == session.DefaultSessionID {
		return ""
	}
	if !validStamp(id) {
		s.stamps.rejected.Add(1)
		return ""
	}
	if s.Sessions != nil {
		if v, _ := s.Sessions.ViewFacts(id); v == nil && !s.admitNewStamp(id) {
			s.stamps.capped.Add(1)
			return ""
		}
	}
	proc := pctx.Headers.Get(attribution.HeaderProc)
	if !validProc(proc) {
		proc = ""
	}
	pctx.SetAttribution(proc, "", name) // as listed, as for every naming header
	if chain := pctx.Headers.Get(attribution.HeaderChain); validStamp(chain) {
		pctx.SetParent(chain, "")
	}
	return id
}

// admitNewStamp takes one place in this minute's window of new stamped sessions for id, false
// when the window is full. An id already admitted in this window takes no second place.
func (s *Server) admitNewStamp(id string) bool {
	limit := s.StampMaxNewPerMinute
	if limit <= 0 {
		limit = defaultStampNewPerMinute
	}
	now := time.Now
	if s.now != nil {
		now = s.now
	}
	t := now()
	st := &s.stamps
	st.mu.Lock()
	defer st.mu.Unlock()
	if t.Sub(st.windowStart) >= time.Minute {
		st.windowStart, st.admitted = t, nil
	}
	if _, ok := st.admitted[id]; ok {
		return true
	}
	if len(st.admitted) >= limit {
		return false
	}
	if st.admitted == nil {
		st.admitted = make(map[string]struct{})
	}
	st.admitted[id] = struct{}{}
	return true
}

// stamped reports whether X-Cortex-Session named the request's session.
func stamped(pctx *pipeline.Context) bool {
	return http.CanonicalHeaderKey(pctx.NamingHeader()) == attribution.HeaderSession
}

// validProc is the rule for an X-Cortex-Proc value: 1 to 256 bytes of printable ASCII
// (0x21 to 0x7E), so no control byte reaches a log or the TUI.
func validProc(v string) bool {
	if len(v) == 0 || len(v) > 256 {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x21 || v[i] > 0x7e {
			return false
		}
	}
	return true
}

// validStamp is the shape rule for a value that a client or an earlier hop
// claims: a stamped session id, a chain session id, or a requester subject.
// It is 1 to 128 bytes, and each byte is in [A-Za-z0-9._:@-]. A byte loop, not
// a regexp, because it runs on every request.
func validStamp(v string) bool {
	if len(v) == 0 || len(v) > 128 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		case c == '.', c == '_', c == ':', c == '@', c == '-':
		default:
			return false
		}
	}
	return true
}
