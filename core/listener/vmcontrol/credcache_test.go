package vmcontrol

import (
	"container/list"
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"log/slog"
)

// fakeClock is the cache's injectable clock: tests move it, never wait on it.
type fakeClock struct{ t time.Time }

func (f *fakeClock) Now() time.Time { return f.t }

type lookupFunc func(ctx context.Context, session, host string) ([]Credential, time.Duration, error)

// newTestCache builds a cache over a fake lookup and a fake clock.
func newTestCache(t *testing.T, fn lookupFunc) (*CredCache, *fakeClock) {
	t.Helper()
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	return &CredCache{
		lookup:  fn,
		timeout: time.Hour,
		now:     clock.Now,
		entries: map[credKey]*list.Element{},
		flights: map[credKey]*credFlight{},
	}, clock
}

func TestCredCache_NotFoundIsACachedEmptyResult(t *testing.T) {
	calls := 0
	c, _ := newTestCache(t, func(context.Context, string, string) ([]Credential, time.Duration, error) {
		calls++
		return nil, 0, &NotFound{Code: "no_credential", TTL: 0}
	})
	creds, err := c.Get(context.Background(), "s1", "example.com")
	if err != nil {
		t.Fatalf("not-found is not an error, got %v", err)
	}
	if len(creds) != 0 {
		t.Fatalf("not-found returns no credentials, got %d", len(creds))
	}
	if calls != 1 {
		t.Fatalf("first Get lookups once, got %d", calls)
	}
	if _, err := c.Get(context.Background(), "s1", "example.com"); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("a cached not-found does not lookup again, got %d calls", calls)
	}
}

func TestCredCache_TTLClamp(t *testing.T) {
	for _, tc := range []struct {
		name string
		ttl  time.Duration
		want time.Duration
	}{
		{"over the cap lowers to 300s", 1000 * time.Second, 300 * time.Second},
		{"under the floor raises to 5s", time.Second, 5 * time.Second},
		{"inside the range stays", 60 * time.Second, 60 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, clock := newTestCache(t, nil)
			c.lookup = func(context.Context, string, string) ([]Credential, time.Duration, error) {
				return nil, 0, &NotFound{Code: "no_credential", TTL: tc.ttl}
			}
			if _, err := c.Get(context.Background(), "s1", "example.com"); err != nil {
				t.Fatal(err)
			}
			e := c.entry(t, "s1", "example.com")
			if got := e.expires.Sub(clock.t); got != tc.want {
				t.Fatalf("TTL = %v, want %v", got, tc.want)
			}
		})
	}
}

// A successful reply's TTL is clamped like a not-found one: the wire can say
// zero, negative or huge, and the entry never outlives 300 s nor lapses early
// (#2388 review).
func TestCredCache_OkReplyTTLClamp(t *testing.T) {
	for _, tc := range []struct {
		name string
		ttl  time.Duration
		want time.Duration
	}{
		{"zero raises to 5s", 0, 5 * time.Second},
		{"negative raises to 5s", -30 * time.Second, 5 * time.Second},
		{"over the cap lowers to 300s", 1000 * time.Second, 300 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, clock := newTestCache(t, func(context.Context, string, string) ([]Credential, time.Duration, error) {
				return []Credential{{Name: "n", Port: 443}}, tc.ttl, nil
			})
			if _, err := c.Get(context.Background(), "s1", "example.com"); err != nil {
				t.Fatal(err)
			}
			e := c.entry(t, "s1", "example.com")
			if got := e.expires.Sub(clock.t); got != tc.want {
				t.Fatalf("TTL = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCredCache_EarliestExpiresAtLowersTTL(t *testing.T) {
	c, clock := newTestCache(t, nil)
	c.lookup = func(context.Context, string, string) ([]Credential, time.Duration, error) {
		return []Credential{
			{Name: "a", ExpiresAt: clock.t.Add(10 * time.Second)},
			{Name: "b", ExpiresAt: clock.t.Add(30 * time.Second)},
		}, 60 * time.Second, nil
	}
	creds, err := c.Get(context.Background(), "s1", "example.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(creds) != 2 {
		t.Fatalf("both credentials kept, got %d", len(creds))
	}
	e := c.entry(t, "s1", "example.com")
	if got := e.expires.Sub(clock.t); got != 10*time.Second {
		t.Fatalf("entry expires at the earliest expiresAt, got %v", got)
	}
}

func TestCredCache_ZeroExpiresAtIsKeptAndDoesNotLowerTTL(t *testing.T) {
	c, clock := newTestCache(t, nil)
	c.lookup = func(context.Context, string, string) ([]Credential, time.Duration, error) {
		return []Credential{
			{Name: "no-expiry"},
			{Name: "b", ExpiresAt: clock.t.Add(30 * time.Second)},
		}, 60 * time.Second, nil
	}
	creds, err := c.Get(context.Background(), "s1", "example.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(creds) != 2 || creds[0].Name != "no-expiry" {
		t.Fatalf("a no-expiry credential is kept whole, got %v", creds)
	}
	e := c.entry(t, "s1", "example.com")
	if got := e.expires.Sub(clock.t); got != 30*time.Second {
		t.Fatalf("a no-expiry credential must not lower the TTL, got %v", got)
	}
}

func TestCredCache_EmptyListIsCached(t *testing.T) {
	calls := 0
	c, _ := newTestCache(t, func(context.Context, string, string) ([]Credential, time.Duration, error) {
		calls++
		return []Credential{}, 60 * time.Second, nil
	})
	creds, err := c.Get(context.Background(), "s1", "example.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(creds) != 0 {
		t.Fatalf("empty list stays empty, got %d", len(creds))
	}
	if _, err := c.Get(context.Background(), "s1", "example.com"); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("an empty list is cached, got %d calls", calls)
	}
}

func TestCredCache_ShortLivedCredentialDropped(t *testing.T) {
	c, clock := newTestCache(t, nil)
	c.lookup = func(context.Context, string, string) ([]Credential, time.Duration, error) {
		return []Credential{
			{Name: "dying", ExpiresAt: clock.t.Add(3 * time.Second)},
			{Name: "living", ExpiresAt: clock.t.Add(30 * time.Second)},
		}, 60 * time.Second, nil
	}
	creds, err := c.Get(context.Background(), "s1", "example.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(creds) != 1 || creds[0].Name != "living" {
		t.Fatalf("only the credential with 5s or more left is kept, got %+v", creds)
	}
	e := c.entry(t, "s1", "example.com")
	if got := e.expires.Sub(clock.t); got != 30*time.Second {
		t.Fatalf("entry TTL follows the surviving credential, got %v", got)
	}
}

func TestCredCache_AllShortLivedBecomesNotFound(t *testing.T) {
	c, clock := newTestCache(t, nil)
	c.lookup = func(context.Context, string, string) ([]Credential, time.Duration, error) {
		return []Credential{{Name: "dying", ExpiresAt: clock.t.Add(3 * time.Second)}}, 60 * time.Second, nil
	}
	creds, err := c.Get(context.Background(), "s1", "example.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(creds) != 0 {
		t.Fatalf("all dropped means no credentials, got %d", len(creds))
	}
	e := c.entry(t, "s1", "example.com")
	if got := e.expires.Sub(clock.t); got != 5*time.Second {
		t.Fatalf("all dropped caches the not-found TTL of 5s, got %v", got)
	}
}

func TestCredCache_ErrorIsNotCached(t *testing.T) {
	calls := 0
	c, _ := newTestCache(t, func(context.Context, string, string) ([]Credential, time.Duration, error) {
		calls++
		return nil, 0, errors.New("control plane down")
	})
	if _, err := c.Get(context.Background(), "s1", "example.com"); err == nil {
		t.Fatal("an error reaches the caller")
	}
	if _, err := c.Get(context.Background(), "s1", "example.com"); err == nil {
		t.Fatal("an error reaches the caller on retry too")
	}
	if calls != 2 {
		t.Fatalf("a retry re-lookups an errored key, got %d calls", calls)
	}
	if n := c.size(); n != 0 {
		t.Fatalf("an error is not cached, %d entries", n)
	}
}

func TestCredCache_ExpiredEntryReLookups(t *testing.T) {
	calls := 0
	c, clock := newTestCache(t, func(context.Context, string, string) ([]Credential, time.Duration, error) {
		calls++
		return nil, 0, &NotFound{Code: "no_credential", TTL: 5 * time.Second}
	})
	if _, err := c.Get(context.Background(), "s1", "example.com"); err != nil {
		t.Fatal(err)
	}
	clock.t = clock.t.Add(6 * time.Second)
	if _, err := c.Get(context.Background(), "s1", "example.com"); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("an expired entry lookups again, got %d calls", calls)
	}
}

func TestCredCache_EvictsOldestByInsertionAt4096(t *testing.T) {
	c, clock := newTestCache(t, nil)
	c.lookup = func(context.Context, string, string) ([]Credential, time.Duration, error) {
		return nil, 0, &NotFound{Code: "no_credential"}
	}
	for i := 0; i < credCacheMax; i++ { // hostName(i) is unique for i < 456976
		if _, err := c.Get(context.Background(), "s1", hostName(i)); err != nil {
			t.Fatal(err)
		}
	}
	clock.t = clock.t.Add(6 * time.Second) // every entry expires; host 0 lookups again
	if _, err := c.Get(context.Background(), "s1", hostName(0)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(context.Background(), "s1", hostName(credCacheMax)); err != nil {
		t.Fatal(err)
	}
	if n := c.size(); n != credCacheMax {
		t.Fatalf("cache holds at most %d entries, got %d", credCacheMax, n)
	}
	c.unlocked(func() {
		if _, ok := c.entries[credKey{"s1", hostName(1)}]; ok {
			t.Fatal("the oldest entry (host 1) must be evicted")
		}
		if _, ok := c.entries[credKey{"s1", hostName(0)}]; !ok {
			t.Fatal("a re-inserted entry must not be evicted")
		}
	})
}

func hostName(i int) string {
	return "h" + string(rune('a'+i%26)) + string(rune('a'+(i/26)%26)) + string(rune('a'+(i/676)%26)) + string(rune('a'+(i/17576)%26))
}

func TestCredCache_SingleFlight(t *testing.T) {
	var calls atomic.Int64
	entered := make(chan struct{})
	release := make(chan struct{})
	c, _ := newTestCache(t, func(context.Context, string, string) ([]Credential, time.Duration, error) {
		calls.Add(1)
		select {
		case entered <- struct{}{}:
		case <-release:
		}
		<-release
		return []Credential{{Name: "one", ExpiresAt: time.Now().Add(time.Hour)}}, 60 * time.Second, nil
	})
	const waiters = 5
	var wg sync.WaitGroup
	results := make([][]Credential, waiters)
	for i := 0; i < waiters; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			creds, err := c.Get(context.Background(), "s1", "example.com")
			if err != nil {
				t.Errorf("waiter %d: %v", i, err)
			}
			results[i] = creds
		}(i)
	}
	<-entered // the lookup is running; the others now pile up on it
	close(release)
	wg.Wait()
	if got := calls.Load(); got != 1 {
		t.Fatalf("concurrent waiters share one lookup, got %d", got)
	}
	for i, creds := range results {
		if len(creds) != 1 || creds[0].Name != "one" {
			t.Fatalf("waiter %d got %+v", i, creds)
		}
	}
}

func TestCredCache_WaiterThatGivesUpGetsItsOwnErr(t *testing.T) {
	lookupDone := make(chan struct{})
	var lookupCtx context.Context
	entered := make(chan struct{})
	c, _ := newTestCache(t, func(ctx context.Context, _, _ string) ([]Credential, time.Duration, error) {
		lookupCtx = ctx
		close(entered)
		<-lookupDone
		return []Credential{{Name: "one", ExpiresAt: time.Now().Add(time.Hour)}}, 60 * time.Second, nil
	})
	got := make(chan error)
	go func() {
		_, err := c.Get(context.Background(), "s1", "example.com")
		got <- err
	}()
	<-entered // the lookup owns the key now

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	gaveUp := make(chan error, 1)
	go func() {
		_, err := c.Get(ctx, "s1", "example.com")
		gaveUp <- err
	}()
	if err := <-gaveUp; !errors.Is(err, context.Canceled) {
		t.Fatalf("a waiter that gives up gets its own ctx.Err(), got %v", err)
	}
	select {
	case <-lookupCtx.Done():
		t.Fatal("a waiter that gives up must not cancel the lookup for the others")
	default:
	}
	close(lookupDone)
	if err := <-got; err != nil {
		t.Fatal(err)
	}
}

func TestCredCache_DropSession(t *testing.T) {
	calls := 0
	c, _ := newTestCache(t, func(_ context.Context, session, host string) ([]Credential, time.Duration, error) {
		calls++
		if host == "other.com" {
			return nil, 0, &NotFound{Code: "no_credential"}
		}
		return []Credential{{Name: "c", Subject: session}}, 60 * time.Second, nil
	})
	for _, host := range []string{"a.example.com", "b.example.com"} {
		if _, err := c.Get(context.Background(), "s1", host); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.Get(context.Background(), "s2", "a.example.com"); err != nil {
		t.Fatal(err)
	}
	c.DropSession("s1")
	if n := c.size(); n != 1 {
		t.Fatalf("DropSession removes every entry of that session, %d left", n)
	}
	// The dropped session lookups again; the other session's entry stays.
	if _, err := c.Get(context.Background(), "s1", "a.example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(context.Background(), "s2", "a.example.com"); err != nil {
		t.Fatal(err)
	}
	if calls != 4 {
		t.Fatalf("only the dropped session re-lookups, got %d calls", calls)
	}
}

// entry returns the cached entry for (session, host); the test fails when
// none is cached.
func (c *CredCache) entry(t *testing.T, session, host string) *credEntry {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[credKey{session, host}]
	if !ok {
		t.Fatalf("no cached entry for (%s, %s)", session, host)
	}
	return e.Value.(*credEntry)
}

func (c *CredCache) size() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

func (c *CredCache) unlocked(f func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f()
}

func TestCredCache_NoCredentialValueInAnyOutput(t *testing.T) {
	var buf strings.Builder
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	const secretValue = "sekret-token-value"
	const secretName = "sekret-cred-name"
	c, _ := newTestCache(t, func(context.Context, string, string) ([]Credential, time.Duration, error) {
		return []Credential{{
			Name: secretName, Subject: secretValue,
			Headers:   []Header{{Name: "Authorization", Value: secretValue}},
			ExpiresAt: time.Unix(1_700_000_100, 0),
		}}, 60 * time.Second, nil
	})
	if _, err := c.Get(context.Background(), "s1", "example.com"); err != nil {
		t.Fatal(err)
	}
	c2, _ := newTestCache(t, func(context.Context, string, string) ([]Credential, time.Duration, error) {
		return nil, 0, errors.New("control plane down")
	})
	if _, err := c2.Get(context.Background(), "s1", "example.com"); err == nil {
		t.Fatal("expected the error path to run")
	}
	if strings.Contains(buf.String(), secretValue) || strings.Contains(buf.String(), secretName) {
		t.Fatalf("a credential value appears in log output: %q", buf.String())
	}
}

func TestRegistry_UnregisterLastVMDropsSessionCache(t *testing.T) {
	reg, _, _, _ := newVMEgressStack(t)
	c, _ := newTestCache(t, func(context.Context, string, string) ([]Credential, time.Duration, error) {
		return []Credential{{Name: "c"}}, 60 * time.Second, nil
	})
	reg.credCache = c
	registerTCPVMOn(t, reg, ConnKey(1), "vm1", "s1")
	registerTCPVMOn(t, reg, ConnKey(1), "vm2", "s1")
	registerTCPVMOn(t, reg, ConnKey(1), "vm3", "s2")
	for _, host := range []string{"a.example.com", "b.example.com"} {
		if _, err := c.Get(context.Background(), "s1", host); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Get(context.Background(), "s2", host); err != nil {
			t.Fatal(err)
		}
	}
	if err := reg.Unregister(ConnKey(1), "vm1"); err != nil {
		t.Fatal(err)
	}
	if n := c.size(); n != 4 {
		t.Fatalf("one VM left of s1 keeps its entries, got %d", n)
	}
	if err := reg.Unregister(ConnKey(1), "vm2"); err != nil {
		t.Fatal(err)
	}
	c.unlocked(func() {
		for k := range c.entries {
			if k.session == "s1" {
				t.Fatalf("entry of s1 survived its last Unregister: %+v", k)
			}
		}
	})
	if n := c.size(); n != 2 {
		t.Fatalf("only s2's entries stay, got %d", n)
	}
}
