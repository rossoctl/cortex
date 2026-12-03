package accounting

import (
	"encoding/json"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/rossoctl/accountant"
)

// siblingsCap and siblingsTrimTo bound siblingStore over all sessions, the same way billingMode
// and the library's own Trackers are bounded (10,000 threads, trimmed to 9,000 by age) —
// threadBilling's old single bound, now threadBillingCap/threadBillingTrimTo (accountant#150).
// siblingThreadsCap bounds the threads of one session, so one busy session cannot push out the
// others: a session past it drops its oldest thread. That thread can still be inside a 1h TTL. Then
// it is a missed sibling, which overstates the rescue, as before this store.
const (
	siblingsCap       = threadBillingCap
	siblingsTrimTo    = threadBillingTrimTo
	siblingThreadsCap = 64
	// siblingOneHourTTL is how long a breakpoint that asks for the 1-hour tier lives, whatever its
	// entry's own ttl says (context-guru#1603, "own lifetime"): a sibling's 1-hour write still
	// warms the cache for an hour even if the reader's own TTL, or the thread's later TTL, is 5
	// minutes.
	siblingOneHourTTL = time.Hour
)

// siblingStore keeps, for each (session, thread), the last forwarded body and its breakpoints, and
// when the request was made. It gives EntryFacts.SharedWarm: the prefix of a request that another
// thread of the session kept warm inside its OWN cache lifetime. A keep-alive rescue must not credit
// that prefix (accountant R54, rossoctl/cortex#2138). It holds the library's Body (hashes and sizes
// only, R2), never content. The library keeps the same Body as the thread's previous request, so the
// two mostly share memory.
//
// It is saved in the Host's snapshot (snapshot.go, Export/Import), so a sibling known before a
// restart is still known after one (context-guru#1603). A missed sibling (never recorded, or past
// its own lifetime by the time of a restart) overstates the rescue, which is what happened before
// this store and before persistence.
type siblingStore struct {
	mu       sync.Mutex
	sessions map[string]map[string]siblingEntry
	n        int // the entries over all sessions
	seq      uint64
}

// siblingRef names one request's entry in the store, so the request can take it out again
// (forget), or correct it (lowerOneHour), once its own usage is known. ok is false when the
// request's write never landed (enter lost the race to a later request of the same thread, or the
// store had no session to write into): forget and lowerOneHour are then no-ops.
type siblingRef struct {
	session, thread string
	seq             uint64
	ok              bool
}

// siblingEntry is a thread's last request. ttl is the lifetime that request's own entry has: a
// breakpoint that asks for 1 hour lives 1 hour regardless (bpLife). prev is the entry this one
// replaced, one level deep: a request that forget or lowerOneHour targets gets its earlier entry
// back, or its own lowered copy.
type siblingEntry struct {
	at    time.Time
	model string // modelID of the request
	fwd   accountant.Body
	bps   []accountant.Breakpoint
	ttl   time.Duration
	seq   uint64
	prev  *siblingEntry
}

// bpLife is how long the cache entry that ends at breakpoint bp lives, counted from its own
// request's time (e.at). A 1-hour breakpoint lives an hour even when the entry's own ttl is
// shorter (context-guru#1603).
func (e siblingEntry) bpLife(bp accountant.Breakpoint) time.Duration {
	if bp.TTL == "1h" {
		return siblingOneHourTTL
	}
	return e.ttl
}

// modelID names the model as the library compares it: ModelKey when set, else Model as written.
func modelID(m accountant.RequestMeta) string {
	if m.ModelKey != "" {
		return m.ModelKey
	}
	return m.Model
}

// sharedWarm is enter without the reference, for a caller that has no later use for it. Tests only;
// the host keeps the reference (enter) so a failed or downgraded request can correct its own entry.
func (s *siblingStore) sharedWarm(meta accountant.RequestMeta, thread string, ttl time.Duration,
	fwd accountant.Body, bps []accountant.Breakpoint, want bool) *accountant.Position {
	pos, _ := s.enter(meta, thread, ttl, fwd, bps, want)
	return pos
}

// enter returns the last position of fwd that a sibling of thread kept warm before at, inside the
// sibling's OWN lifetime (never this request's), then records this request as the thread's last.
// want is true only when the library will read the result (a request that carries a keep-alive
// ping's facts): the bodies are compared only then.
//
// The host chooses the siblings: another thread of the session, on the same model, whose last
// request was not after this one. The provider caches each model apart, so a thread on another
// model keeps nothing warm for this one (the library seeds a fork from its parent on the same
// rule). When either model is unknown, the thread counts: that can only lower a saving.
// accountant.SharedWarmFrom decides where the shared prefix ends.
//
// at is the request's own time (RequestMeta.At), not the time this runs: records end on their own
// goroutines, in any order. A sibling whose record has not ended yet is missed, and the rescue is
// then overstated, as before this store. A sibling that got an error (a 429) did not warm the
// cache, but it still lowers the rescue: a doubtful figure may only lower a saving (R54). A request
// this host itself later learns was rejected is taken out again (forget).
//
// ref.ok is false when this request's own write lost the race to a later request of the same
// thread (putLocked): forget and lowerOneHour then do nothing for it.
func (s *siblingStore) enter(meta accountant.RequestMeta, thread string, ttl time.Duration,
	fwd accountant.Body, bps []accountant.Breakpoint, want bool) (*accountant.Position, siblingRef) {
	session, at, model := meta.Session, meta.At, modelID(meta)
	if session == "" {
		return nil, siblingRef{}
	}
	var sibs []accountant.Sibling
	s.mu.Lock()
	threads := s.sessions[session]
	if want {
		for id, e := range threads {
			if id == thread || e.at.After(at) || (model != "" && e.model != "" && e.model != model) {
				continue
			}
			age := at.Sub(e.at)
			if len(e.bps) == 0 { // no breakpoint: automatic prefix caching, the whole prefix lives e.ttl
				if age <= e.ttl {
					sibs = append(sibs, accountant.Sibling{Body: e.fwd})
				}
				continue
			}
			var live []accountant.Breakpoint // an expired breakpoint is left out; none left means no sibling
			for _, bp := range e.bps {
				if age <= e.bpLife(bp) {
					live = append(live, bp)
				}
			}
			if len(live) > 0 {
				sibs = append(sibs, accountant.Sibling{Body: e.fwd, Breakpoints: live})
			}
		}
	}
	ref := s.putLocked(session, thread, siblingEntry{at: at, model: model, fwd: fwd, bps: bps, ttl: ttl})
	s.mu.Unlock()
	if len(sibs) == 0 {
		return nil, ref
	}
	return accountant.SharedWarmFrom(fwd, sibs), ref
}

// forget takes a request's own write out of the store again: it turned out not to have written
// the cache (a rejected response), so it is no sibling (context-guru#1603). The thread gets its
// earlier entry back, if it had one. A ref whose write already lost the race (ok false), or whose
// entry a trim or a later write has since removed or replaced, changes nothing.
func (s *siblingStore) forget(ref siblingRef) {
	s.editLocked(ref, func(threads map[string]siblingEntry, e siblingEntry) {
		switch {
		case e.seq == ref.seq && e.prev != nil:
			threads[ref.thread] = *e.prev
		case e.seq == ref.seq:
			delete(threads, ref.thread)
			s.n--
			if len(threads) == 0 {
				delete(s.sessions, ref.session)
			}
		case e.prev != nil && e.prev.seq == ref.seq:
			e.prev = nil
			threads[ref.thread] = e
		}
	})
}

// lowerOneHour sets the 1-hour breakpoints of a request's own entry to 5 minutes, and its ttl to
// at most 5 minutes: the reader's own usage showed the gateway billed no 1-hour write
// (Host.compute's lowered), so a sibling must not credit the hour this entry asked for but never
// got (context-guru#1603). A ref whose entry is gone, as forget's doc comment describes, changes
// nothing.
func (s *siblingStore) lowerOneHour(ref siblingRef) {
	lower := func(e *siblingEntry) {
		bps := append([]accountant.Breakpoint(nil), e.bps...)
		for i := range bps {
			if bps[i].TTL == "1h" {
				bps[i].TTL = "5m"
			}
		}
		e.bps = bps
		e.ttl = min(e.ttl, 5*time.Minute)
	}
	s.editLocked(ref, func(threads map[string]siblingEntry, e siblingEntry) {
		switch {
		case e.seq == ref.seq:
			lower(&e)
			threads[ref.thread] = e
		case e.prev != nil && e.prev.seq == ref.seq:
			p := *e.prev
			lower(&p)
			e.prev = &p
			threads[ref.thread] = e
		}
	})
}

// editLocked runs f on ref's thread, under the store lock, when the ref is live (ok, and its
// session and thread are still in the store). f's threads argument is the ref's session's thread
// map, so f can replace or delete the entry in place.
func (s *siblingStore) editLocked(ref siblingRef, f func(threads map[string]siblingEntry, e siblingEntry)) {
	if !ref.ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	threads := s.sessions[ref.session]
	if threads == nil {
		return
	}
	e, ok := threads[ref.thread]
	if !ok {
		return
	}
	f(threads, e)
}

// putLocked keeps e as thread's last request, unless the thread already has a later one, and
// trims the store past its bounds. ok is false when the thread already has a later request: e is
// not written, and the returned ref is the zero value.
func (s *siblingStore) putLocked(session, thread string, e siblingEntry) siblingRef {
	if s.sessions == nil {
		s.sessions = map[string]map[string]siblingEntry{}
	}
	threads := s.sessions[session]
	if threads == nil {
		threads = map[string]siblingEntry{}
		s.sessions[session] = threads
	}
	old, had := threads[thread]
	if had && old.at.After(e.at) {
		return siblingRef{} // a later request of the thread ended first
	}
	if !had {
		if len(threads) >= siblingThreadsCap {
			oldest := ""
			for id, t := range threads {
				if oldest == "" || t.at.Before(threads[oldest].at) {
					oldest = id
				}
			}
			delete(threads, oldest)
			s.n--
		}
		s.n++
	}
	s.seq++
	e.seq = s.seq
	if had {
		o := old
		o.prev = nil
		e.prev = &o
	}
	threads[thread] = e
	if s.n > siblingsCap {
		s.trimLocked()
	}
	return siblingRef{session: session, thread: thread, seq: e.seq, ok: true}
}

// trimLocked drops the oldest entries down to siblingsTrimTo, so the sort runs once for each
// tenth of the cap.
func (s *siblingStore) trimLocked() {
	type aged struct {
		session, thread string
		at              time.Time
	}
	all := make([]aged, 0, s.n)
	for sess, threads := range s.sessions {
		for id, e := range threads {
			all = append(all, aged{sess, id, e.at})
		}
	}
	slices.SortFunc(all, func(a, b aged) int { return a.at.Compare(b.at) })
	for _, a := range all[:len(all)-siblingsTrimTo] {
		threads := s.sessions[a.session]
		delete(threads, a.thread)
		if len(threads) == 0 {
			delete(s.sessions, a.session)
		}
	}
	s.n = siblingsTrimTo
}

// len returns the entries over all sessions. Tests only.
func (s *siblingStore) len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.n
}

// siblingWire is one thread's entry in the snapshot file: hashes, sizes, times and lifetimes,
// never content (R2). The prev chain is not saved: a restart loses the one level of rollback a
// forget or a lowerOneHour still in flight at save time would have used, which only means that one
// request's own correction is lost, never another's.
type siblingWire struct {
	At    time.Time               `json:"at"`
	Model string                  `json:"model,omitempty"`
	Fwd   accountant.Body         `json:"fwd"`
	BPs   []accountant.Breakpoint `json:"bps,omitempty"`
	TTL   time.Duration           `json:"ttl"`
}

// export returns the store for the snapshot file, session by session and thread by thread, at
// the given time (the Host's own clock). An entry no breakpoint could still credit — its age is
// already past siblingOneHourTTL, the longest any breakpoint lives (bpLife) — is left out: it
// could never be a live sibling again, and keeping it would only cost the file bytes (review
// finding on PR #2275, alongside the size cap trimSiblingsWire enforces).
func (s *siblingStore) export(now time.Time) map[string]map[string]siblingWire {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.sessions) == 0 {
		return nil
	}
	out := make(map[string]map[string]siblingWire, len(s.sessions))
	for sess, threads := range s.sessions {
		var th map[string]siblingWire
		for id, e := range threads {
			if now.Sub(e.at) > siblingOneHourTTL {
				continue
			}
			if th == nil {
				th = make(map[string]siblingWire, len(threads))
			}
			th[id] = siblingWire{At: e.at, Model: e.model, Fwd: e.fwd, BPs: e.bps, TTL: e.ttl}
		}
		if len(th) > 0 {
			out[sess] = th
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// importFrom replaces the store with what export made, at the given time (the Host's own clock
// at restore). It drops an entry that died between the save and this restore (the same
// siblingOneHourTTL rule export's own doc comment describes), and keeps the same bounds as the
// live store otherwise: at most siblingsCap entries over all sessions, and siblingThreadsCap
// threads of one session (the newest ones); only a hand-edited file can exceed either, because
// export never does.
func (s *siblingStore) importFrom(in map[string]map[string]siblingWire, now time.Time) {
	sessions := map[string]map[string]siblingEntry{}
	n, seq := 0, uint64(0)
	for sess, th := range in {
		threads := map[string]siblingEntry{}
		for id, w := range th {
			if now.Sub(w.At) > siblingOneHourTTL {
				continue
			}
			seq++
			threads[id] = siblingEntry{at: w.At, model: w.Model, fwd: w.Fwd, bps: w.BPs, ttl: w.TTL, seq: seq}
			n++
			if len(threads) > siblingThreadsCap {
				oldest := ""
				for tid, e := range threads {
					if oldest == "" || e.at.Before(threads[oldest].at) {
						oldest = tid
					}
				}
				delete(threads, oldest)
				n--
			}
		}
		if len(threads) > 0 {
			sessions[sess] = threads
			if n > siblingsCap {
				break // export never gives more sessions than fit; only a hand-edited file does
			}
		}
	}
	s.mu.Lock()
	s.sessions, s.n, s.seq = sessions, n, seq
	s.mu.Unlock()
}

// trimSiblingsWire returns in with the entries seen longest ago left out, so its own marshaled
// JSON is at most max bytes: export's own bound (siblingsCap entries, each holding a whole
// forwarded Body) does not by itself keep the snapshot file under snapshotMaxBytes (review
// finding). It keeps the newest entries; dropped is how many it left out. Each entry's own
// marshaled size is computed once, the same approach trimSnapshot (snapshot_trim.go) uses for the
// tracker state, rather than re-marshaling the whole map on every entry considered.
func trimSiblingsWire(in map[string]map[string]siblingWire, max int) (out map[string]map[string]siblingWire, dropped int) {
	type aged struct {
		session, thread string
		at              time.Time
		size            int
	}
	var all []aged
	total := 0
	for sess, threads := range in {
		// encoding/json escapes a map key same as any string (<, >, &, control characters,
		// U+2028/2029, invalid UTF-8: up to 6 bytes each), so its encoded length, not len(sess),
		// is the key's real contribution. Session and thread ids are normally UUIDs, where the
		// two are equal, but this must stay an upper bound regardless (review finding).
		sessKey, err := json.Marshal(sess)
		if err != nil {
			continue
		}
		for id, w := range threads {
			raw, err := json.Marshal(w)
			if err != nil {
				continue // defensive; export's own siblingWire values always marshal
			}
			idKey, err := json.Marshal(id)
			if err != nil {
				continue
			}
			// The entry's own bytes, plus its two encoded keys, and the punctuation the two
			// nested objects and their separators add: room to spare, like snapshotFileOverhead.
			n := len(raw) + len(sessKey) + len(idKey) + 16
			all = append(all, aged{sess, id, w.At, n})
			total += n
		}
	}
	if total <= max {
		return in, 0
	}
	// Newest first; equal ages keep the map's own (arbitrary) order, same as trimSnapshot.
	sort.SliceStable(all, func(i, j int) bool { return all[i].at.After(all[j].at) })
	out = map[string]map[string]siblingWire{}
	size := 0
	kept := 0
	for _, a := range all {
		if size+a.size > max {
			break
		}
		size += a.size
		kept++
		th := out[a.session]
		if th == nil {
			th = map[string]siblingWire{}
			out[a.session] = th
		}
		th[a.thread] = in[a.session][a.thread]
	}
	return out, len(all) - kept
}
