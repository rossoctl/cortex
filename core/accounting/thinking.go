package accounting

import (
	"sync"

	"github.com/rossoctl/accountant"
)

// thinkingMax is the number of thinking blocks thinkingCounts keeps. A Claude Code turn makes about
// one block, so this is some thousands of turns across all sessions. An entry costs about 24 bytes.
// It mirrors context-guru/thinkcount.DefaultMax; core/accounting may not import context-guru
// (boundary_test.go), so the table is reimplemented here from accountant primitives only.
const thinkingMax = 20000

// thinkingMaxRecord is the most blocks one response may record. A real response makes a few; more is
// a client or an upstream that could push every other entry out of the shared table, so its counts
// are not kept. Mirrors thinkcount's maxRecord.
const thinkingMaxRecord = 64

// thinkingCounts is a bounded map from accountant.OpaqueKey to a thinking block's token count, so the
// accountant can price a block the client sends back at its own count instead of the fixed price
// (accountant design D16, rossoctl/cortex#2280 item 4). It records the blocks of each response and
// is read when the next request is parsed (wire.ParseCounted). It is process-wide: a thinking
// signature is cryptographically unique, so it never collides across sessions, and one bounded
// table is all the context-guru proxy keeps too (accrec.Recorder.Thinking).
//
// It is in memory only. A process restart loses the counts, and every block then keeps the fixed
// price until its response is seen again — the safe fallback. Persisting it across a restart is a
// separate concern from this fix (the snapshot format is the library's), so it is left out here.
//
// It is safe for concurrent use. When it is full, the oldest entry goes first.
type thinkingCounts struct {
	mu    sync.Mutex
	max   int
	m     map[uint64]int32
	order []uint64 // a ring of the keys in insertion order
	head  int      // the oldest key, once the ring is full
}

// newThinkingCounts makes a table that keeps at most max blocks; max <= 0 means thinkingMax.
func newThinkingCounts(max int) *thinkingCounts {
	if max <= 0 {
		max = thinkingMax
	}
	return &thinkingCounts{max: max, m: map[uint64]int32{}}
}

// Lookup is the accountant.OpaqueCount of the table: the token count stored under key, if any.
// Nil-safe: a nil table knows no count, so wire.ParseCounted falls back to the fixed price.
func (t *thinkingCounts) Lookup(key uint64) (int, bool) {
	if t == nil {
		return 0, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	n, ok := t.m[key]
	return int(n), ok
}

// record stores the counts of one response: its thinking tokens split between its opaque strings by
// length (accountant.SplitOpaqueTokens), each under its accountant.OpaqueKey. It does nothing for a
// response with no tokens, no blocks, or more blocks than thinkingMaxRecord. Nil-safe.
func (t *thinkingCounts) record(opaques []string, tokens int) {
	if t == nil || tokens <= 0 || len(opaques) == 0 || len(opaques) > thinkingMaxRecord {
		return
	}
	parts := accountant.SplitOpaqueTokens(opaques, tokens)
	t.mu.Lock()
	defer t.mu.Unlock()
	for i, s := range opaques {
		if s != "" {
			t.put(accountant.OpaqueKey(s), parts[i])
		}
	}
}

// put stores one count. The caller holds mu.
func (t *thinkingCounts) put(key uint64, tokens int) {
	if tokens > 1<<31-1 {
		tokens = 1<<31 - 1
	}
	if _, ok := t.m[key]; ok { // the same block again: keep its place, take the new count
		t.m[key] = int32(tokens)
		return
	}
	if len(t.order) < t.max {
		t.order = append(t.order, key)
	} else {
		delete(t.m, t.order[t.head])
		t.order[t.head] = key
		t.head = (t.head + 1) % t.max
	}
	t.m[key] = int32(tokens)
}

// len is the number of blocks the table holds. Nil-safe. For tests.
func (t *thinkingCounts) len() int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.m)
}
