package vmcontrol

import (
	"container/list"
	"context"
	"log/slog"
	"sync"
	"time"
)

// credCacheMax is moca's cache size: 4096 entries, oldest-by-insertion
// evicted when full (#2088 T5).
const credCacheMax = 4096

// credKey is one cache entry's key: moca's (session, host).
type credKey struct {
	session, host string
}

// credEntry is one cached answer: the credentials (empty for a not-found or
// an empty reply — both are valid results) and when the entry expires.
type credEntry struct {
	key     credKey
	creds   []Credential
	expires time.Time
}

// credFlight is one in-progress lookup; concurrent Get calls of the same key
// wait on done instead of starting their own.
type credFlight struct {
	done chan struct{}
}

// CredCache caches CredClient.Lookup answers per (session, host), exactly
// moca's cache (#2088): a reply's TTL clamped to 5-300 s from the start of
// the lookup and lowered to the earliest credential expiresAt, a credential
// with less than 5 s left dropped (all dropped = the not-found TTL of 5 s),
// an empty list cached and an error never cached, at most 4096 entries with
// the oldest-by-insertion evicted, one lookup at a time per key, and
// DropSession for the registry's Unregister path.
type CredCache struct {
	// lookup is the client's Lookup; a field so the tests can fake it.
	lookup  func(ctx context.Context, session, host string) ([]Credential, time.Duration, error)
	timeout time.Duration
	now     func() time.Time

	mu      sync.Mutex
	entries map[credKey]*list.Element // value *credEntry; the list's front is the oldest
	order   list.List
	flights map[credKey]*credFlight
}

// NewCredCache wraps c. The lookup runs detached from any caller's context,
// bounded by the client's own timeout, so one waiter giving up never cancels
// the lookup the others share.
func NewCredCache(c *CredClient) *CredCache {
	return &CredCache{
		lookup:  c.Lookup,
		timeout: c.settings.Timeout,
		now:     time.Now,
		entries: map[credKey]*list.Element{},
		flights: map[credKey]*credFlight{},
	}
}

// Get returns the credentials for (session, host). A not-found is a valid
// empty result, not an error. A caller whose context ends while it waits on
// a shared lookup gets its own ctx.Err(); the lookup itself keeps running
// for the other waiters.
func (c *CredCache) Get(ctx context.Context, session, host string) ([]Credential, error) {
	key := credKey{session, host}
	for {
		c.mu.Lock()
		if el, ok := c.entries[key]; ok {
			e := el.Value.(*credEntry)
			if c.now().Before(e.expires) {
				creds := e.creds
				c.mu.Unlock()
				return creds, nil
			}
			c.order.Remove(el)
			delete(c.entries, key)
		}
		if f, ok := c.flights[key]; ok {
			c.mu.Unlock()
			select {
			case <-f.done:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		f := &credFlight{done: make(chan struct{})}
		c.flights[key] = f
		c.mu.Unlock()

		start := c.now()
		creds, ttl, err := c.lookupDetached(session, host)
		var entry *credEntry
		switch nerr := err.(type) {
		case nil:
			entry = c.okEntry(key, creds, ttl, start)
		case *NotFound:
			entry = &credEntry{key: key, creds: nil, expires: start.Add(clampTTL(nerr.TTL))}
		default:
			// An error is never cached; the next Get lookups again. The
			// message carries no credential value (T4's rule).
			slog.Warn("moca credential lookup failed", "error", err.Error())
		}

		c.mu.Lock()
		delete(c.flights, key)
		if entry != nil {
			c.store(entry)
		}
		c.mu.Unlock()
		close(f.done)
		if _, notFound := err.(*NotFound); notFound {
			return nil, nil // a valid empty result, not an error
		}
		if entry != nil {
			creds = entry.creds // the dropped-short-lived credentials are filtered out
		}
		return creds, err
	}
}

// DropSession removes every entry of a session. The registry calls it when
// the last binding of that session unregisters.
func (c *CredCache) DropSession(session string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, el := range c.entries {
		if key.session == session {
			c.order.Remove(el)
			delete(c.entries, key)
		}
	}
}

// lookupDetached runs one lookup on its own context, so a waiter that gives
// up does not cancel it for the others.
func (c *CredCache) lookupDetached(session, host string) ([]Credential, time.Duration, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	return c.lookup(ctx, session, host)
}

// okEntry builds the entry for a successful reply: the reply's TTL clamped
// to 5-300 s from the start of the lookup, credentials with less than 5 s
// left dropped, and the TTL lowered to the earliest expiresAt. With every
// credential dropped, the entry is the not-found one with a 5 s TTL.
func (c *CredCache) okEntry(key credKey, creds []Credential, ttl time.Duration, start time.Time) *credEntry {
	kept := creds[:0]
	earliest := time.Time{}
	for _, cred := range creds {
		// A zero ExpiresAt means the credential does not lapse.
		if !cred.ExpiresAt.IsZero() && cred.ExpiresAt.Sub(start) < 5*time.Second {
			continue
		}
		if !cred.ExpiresAt.IsZero() && (earliest.IsZero() || cred.ExpiresAt.Before(earliest)) {
			earliest = cred.ExpiresAt
		}
		kept = append(kept, cred)
	}
	if len(kept) == 0 {
		return &credEntry{key: key, creds: []Credential{}, expires: start.Add(5 * time.Second)}
	}
	expires := start.Add(clampTTL(ttl))
	if !earliest.IsZero() && earliest.Before(expires) {
		expires = earliest
	}
	return &credEntry{key: key, creds: kept, expires: expires}
}

// store inserts entry at the back of the order and evicts the
// oldest-by-insertion past credCacheMax. Caller holds c.mu.
func (c *CredCache) store(entry *credEntry) {
	c.entries[entry.key] = c.order.PushBack(entry)
	for len(c.entries) > credCacheMax {
		oldest := c.order.Front()
		c.order.Remove(oldest)
		delete(c.entries, oldest.Value.(*credEntry).key)
	}
}
