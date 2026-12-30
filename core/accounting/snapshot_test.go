package accounting

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
)

// logIntField returns the int value of key=NNN in logs, the last match if more than one.
// It fails the test if the key is not present or is not an int.
func logIntField(t *testing.T, logs *bytes.Buffer, key string) int {
	t.Helper()
	re := regexp.MustCompile(key + `=(-?\d+)`)
	matches := re.FindAllStringSubmatch(logs.String(), -1)
	if len(matches) == 0 {
		t.Fatalf("no %s= field in logs:\n%s", key, logs)
	}
	n, err := strconv.Atoi(matches[len(matches)-1][1])
	if err != nil {
		t.Fatalf("%s field %q is not an int: %v", key, matches[len(matches)-1][1], err)
	}
	return n
}

// captureWarn sends WARN and above to a buffer for the rest of the test.
func captureWarn(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &logs
}

// hostWithState is a Host at path whose Trackers hold one thread with an active change.
func hostWithState(t *testing.T, path string, now func() time.Time) *Host {
	t.Helper()
	h := New(Options{SnapshotPath: path, Now: now})
	pctx := request(t, h, "s1", "/v1/messages", clientBody("hi"), &operator{fwd: forwardedBody("hi"), ops: []accountant.Operation{pruneOp()}}, 200, coldUsage())
	if _, ok := h.Compute(pctx); !ok {
		t.Fatal("no Result")
	}
	return h
}

func TestSnapshot_RoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "accountant-state.json")
	h := hostWithState(t, path, nil)
	want, err := h.rec.Trackers.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", info.Mode().Perm())
	}
	var f map[string]any
	data, _ := os.ReadFile(path)
	if err := json.Unmarshal(data, &f); err != nil || f["savedAt"] == nil || f["state"] == nil {
		t.Fatalf("file = %s, want {savedAt, state}", data)
	}
	if _, err := time.Parse(time.RFC3339, f["savedAt"].(string)); err != nil {
		t.Errorf("savedAt is not RFC3339: %v", err)
	}

	again := New(Options{SnapshotPath: path})
	t.Cleanup(func() { _ = again.Close() })
	got, err := again.rec.Trackers.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("restored state differs:\n got %s\nwant %s", got, want)
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Errorf("directory holds %d files, want only the snapshot (no temp file left)", len(entries))
	}
}

func TestSnapshot_OlderThanHourIgnored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accountant-state.json")
	old := time.Now().Add(-61 * time.Minute)
	h := hostWithState(t, path, func() time.Time { return old })
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	logs := captureWarn(t)
	fresh := New(Options{SnapshotPath: path})
	t.Cleanup(func() { _ = fresh.Close() })
	state, _ := fresh.rec.Trackers.Snapshot()
	if strings.Contains(string(state), "test:big") {
		t.Errorf("a snapshot older than 1h was restored: %s", state)
	}
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 {
		t.Errorf("WARN lines = %d, want 1:\n%s", n, logs)
	}
}

// Review (r4659043710): a SavedAt in the future (clock stepped back) must be rejected too, with
// its own message rather than the over-age one.
func TestSnapshot_FutureClockIgnored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accountant-state.json")
	future := time.Now().Add(10 * time.Minute)
	h := hostWithState(t, path, func() time.Time { return future })
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	logs := captureWarn(t)
	fresh := New(Options{SnapshotPath: path})
	t.Cleanup(func() { _ = fresh.Close() })
	state, _ := fresh.rec.Trackers.Snapshot()
	if strings.Contains(string(state), "test:big") {
		t.Errorf("a snapshot saved in the future was restored: %s", state)
	}
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 {
		t.Errorf("WARN lines = %d, want 1:\n%s", n, logs)
	}
	if strings.Contains(logs.String(), "older than") {
		t.Errorf("future SavedAt logged the over-age message, not the future-clock one:\n%s", logs)
	}
}

// Review Focus 5: a corrupt snapshot starts fresh with one WARN and does not stop the host.
func TestSnapshot_CorruptIgnored(t *testing.T) {
	for name, content := range map[string]string{
		"not JSON":        "{{{",
		"no savedAt":      `{"state":"e30="}`,
		"state not state": `{"savedAt":"` + time.Now().UTC().Format(time.RFC3339) + `","state":"bm90IGpzb24="}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "accountant-state.json")
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			logs := captureWarn(t)
			h := New(Options{SnapshotPath: path})
			t.Cleanup(func() { _ = h.Close() })
			if n := strings.Count(logs.String(), "level=WARN"); n != 1 {
				t.Errorf("WARN lines = %d, want 1:\n%s", n, logs)
			}
			pctx := request(t, h, "s1", "/v1/messages", clientBody("hi"), &operator{fwd: forwardedBody("hi")}, 200, coldUsage())
			if _, ok := h.Compute(pctx); !ok {
				t.Error("the host does not work after a corrupt snapshot")
			}
		})
	}
}

// TestSnapshot_SiblingsSurviveARestart: a sibling known before a restart is still known after
// one, from the snapshot file (context-guru#1603). Without it, a missed sibling overstates a
// keep-alive rescue right after every restart.
func TestSnapshot_SiblingsSurviveARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "accountant-state.json")
	now := pingT0.Add(time.Minute)
	h := New(Options{SnapshotPath: path, Now: func() time.Time { return now }})
	fwdB, bpsB := parsed(t, subagentBody("task B"))
	h.rec.Siblings.Enter(rm("s1", pingT0), "b", 5*time.Minute, fwdB, bpsB, true)
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	again := New(Options{SnapshotPath: path, Now: func() time.Time { return now }})
	t.Cleanup(func() { _ = again.Close() })
	fwdA, bpsA := parsed(t, subagentBody("task A"))
	if got := again.rec.Siblings.SharedWarm(rm("s1", pingT0.Add(time.Minute)), "a", 5*time.Minute, fwdA, bpsA, true); got == nil {
		t.Error("a restart lost b's sibling entry")
	}
}

// TestSnapshot_SiblingsSurviveAnOverCapState: an over-cap tracker state is the ordinary case the
// cap exists for (snapshotMaxBytes's own doc comment), not a corner case, so it must not starve
// the siblings of their share of the file (review finding on PR #2275: budgeting the state first
// left the siblings almost nothing as soon as the state alone was over the cap).
func TestSnapshot_SiblingsSurviveAnOverCapState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accountant-state.json")
	h := hostWithThreads(t, path, "s-old", "s-mid", "s-new")
	full, err := h.rec.Trackers.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	fwd, bps := parsed(t, subagentBody("task"))
	h.rec.Siblings.Enter(rm("s1", h.now()), "b", 5*time.Minute, fwd, bps, true)

	prev := snapshotMaxBytes
	// A file cap whose state budget, by itself, is a couple of threads short of the full state:
	// the state is over the cap, the normal case the cap exists for.
	snapshotMaxBytes = base64.StdEncoding.EncodedLen(len(full)-3) + snapshotFileOverhead
	t.Cleanup(func() { snapshotMaxBytes = prev })
	if err := h.save(); err != nil {
		t.Fatalf("save over the state cap: %v", err)
	}

	again := New(Options{SnapshotPath: path, Now: h.now})
	t.Cleanup(func() { _ = again.Close() })
	fwdA, bpsA := parsed(t, subagentBody("task A"))
	if got := again.rec.Siblings.SharedWarm(rm("s1", h.now().Add(time.Minute)), "a", 5*time.Minute, fwdA, bpsA, true); got == nil {
		t.Error("the sibling was starved by an over-cap tracker state")
	}
}

// TestSnapshot_SiblingsOverTheCapAreTrimmed: the sibling store is bounded by entry count
// (siblingsCap), not by size, and each entry holds a whole forwarded Body, so it can push the
// saved file past snapshotMaxBytes on its own, even with an empty tracker state (review finding
// on PR #2275). save must trim it the same way it trims the tracker state, not skip the cap.
func TestSnapshot_SiblingsOverTheCapAreTrimmed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accountant-state.json")
	now := pingT0.Add(time.Minute)
	h := New(Options{SnapshotPath: path, Now: func() time.Time { return now }})
	t.Cleanup(func() { _ = h.Close() })

	fwd, bps := parsed(t, subagentBody("task"))
	for i := range 20 {
		h.rec.Siblings.Enter(rm("s1", pingT0.Add(time.Duration(i)*time.Second)), fmt.Sprintf("t%d", i), 5*time.Minute, fwd, bps, true)
	}
	full, err := json.Marshal(h.rec.Siblings.Export(now))
	if err != nil {
		t.Fatal(err)
	}

	logs := captureWarn(t)
	prev := snapshotMaxBytes
	// A file cap with room for only about half the siblings, on top of the (empty) tracker state.
	snapshotMaxBytes = snapshotFileOverhead + len(full)/2
	t.Cleanup(func() { snapshotMaxBytes = prev })
	for i := 0; i < 3; i++ {
		if err := h.save(); err != nil {
			t.Fatalf("save over the siblings cap: %v", err)
		}
	}
	if n := strings.Count(logs.String(), "over its share of the snapshot's size limit"); n != 1 {
		t.Errorf("%d WARNs for three saves over the siblings cap, want 1:\n%s", n, logs)
	}

	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() > int64(snapshotMaxBytes) {
		t.Fatalf("the saved file is %d bytes, over the %d cap", fi.Size(), snapshotMaxBytes)
	}

	again := New(Options{SnapshotPath: path, Now: func() time.Time { return now }})
	t.Cleanup(func() { _ = again.Close() })
	if n := again.rec.Siblings.Len(); n == 0 || n >= 20 {
		t.Errorf("restored siblings = %d, want some but fewer than 20 (trimmed)", n)
	}
	// The host's own memory still holds every entry: only the file was trimmed.
	if n := h.rec.Siblings.Len(); n != 20 {
		t.Errorf("host's own memory holds %d siblings, want all 20", n)
	}
}

// TestSnapshot_FileUsesHostSnapshotFormat pins the on-disk shape to accountant/host/snapshot's
// Payload (savedAt, state, extra.siblings), not core/accounting's own former snapshotFile shape
// (savedAt, state, top-level siblings). The repo owner approved this format change
// (accountant#150 phase 6 item 4): see TestSnapshot_UpgradeFromOldFormatKeepsStateLosesSiblings
// for what a process with an old-format file on disk gets on the one restart that crosses it.
func TestSnapshot_FileUsesHostSnapshotFormat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accountant-state.json")
	now := pingT0.Add(time.Minute)
	h := New(Options{SnapshotPath: path, Now: func() time.Time { return now }})
	fwd, bps := parsed(t, subagentBody("task"))
	h.rec.Siblings.Enter(rm("s1", pingT0), "b", 5*time.Minute, fwd, bps, true)
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f map[string]any
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	if _, ok := f["siblings"]; ok {
		t.Errorf("file has a top-level %q key, want siblings nested under extra: %s", "siblings", data)
	}
	extra, ok := f["extra"].(map[string]any)
	if !ok {
		t.Fatalf("file has no extra object: %s", data)
	}
	if _, ok := extra["siblings"]; !ok {
		t.Errorf("extra has no %q key: %s", "siblings", data)
	}
}

// TestSnapshot_UpgradeFromOldFormatKeepsStateLosesSiblings: the repo owner approved a format
// change (accountant#150 phase 6 item 4) to adopt accountant/host/snapshot.Payload. savedAt and
// state keep the same JSON keys as core/accounting's former snapshotFile, so a process upgraded
// in place still restores its priced-request Tracker state from an old-format file (no cold
// start on the whole state, unlike the plan's original worst case). Only the old file's
// top-level "siblings" key is lost: encoding/json ignores an object field Payload does not
// declare, and the new code only reads siblings from Extra["siblings"]. The next save after the
// restart writes the new shape, so this is a one-time loss on the upgrade restart, not an
// ongoing one.
func TestSnapshot_UpgradeFromOldFormatKeepsStateLosesSiblings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accountant-state.json")
	now := pingT0.Add(time.Minute)
	h := hostWithState(t, path, func() time.Time { return now })
	wantState, err := h.rec.Trackers.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	fwd, bps := parsed(t, subagentBody("task"))
	h.rec.Siblings.Enter(rm("s1", pingT0), "b", 5*time.Minute, fwd, bps, true)
	if err := h.save(); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Rewrite the file in the OLD shape: same savedAt/state keys, siblings at the top level
	// instead of nested under extra.
	old := struct {
		SavedAt  time.Time                         `json:"savedAt"`
		State    []byte                            `json:"state"`
		Siblings map[string]map[string]siblingWire `json:"siblings,omitempty"`
	}{SavedAt: now.UTC(), State: wantState, Siblings: map[string]map[string]siblingWire{"s1": {"b": {}}}}
	data, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	logs := captureWarn(t)
	again := New(Options{SnapshotPath: path, Now: func() time.Time { return now }})
	t.Cleanup(func() { _ = again.Close() })
	if logs.Len() != 0 {
		t.Errorf("an old-format file (readable keys) logged a WARN, want silent restore:\n%s", logs)
	}
	gotState, err := again.rec.Trackers.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotState, wantState) {
		t.Errorf("tracker state was NOT carried over from the old-format file:\n got %s\nwant %s", gotState, wantState)
	}
	if n := again.rec.Siblings.Len(); n != 0 {
		t.Errorf("siblings = %d, want 0: the old file's top-level siblings key is not read by the new format", n)
	}
}

func TestSnapshot_MissingFileIsSilent(t *testing.T) {
	logs := captureWarn(t)
	h := New(Options{SnapshotPath: filepath.Join(t.TempDir(), "accountant-state.json")})
	t.Cleanup(func() { _ = h.Close() })
	if logs.Len() != 0 {
		t.Errorf("a first start logged:\n%s", logs)
	}
}

// The periodic save is skipped when nothing changed: the library's Snapshot holds its tracker
// lock for the whole marshal. A record marks the state changed; an idle host does not.
func TestSnapshot_OnlyARecordMarksTheStateChanged(t *testing.T) {
	h := New(Options{})
	t.Cleanup(func() { _ = h.Close() })
	if h.dirty.Load() {
		t.Fatal("a new host is marked changed")
	}
	pctx := request(t, h, "s1", "/v1/messages", clientBody("hi"), &operator{fwd: forwardedBody("hi")}, 200, coldUsage())
	if _, ok := h.Compute(pctx); !ok {
		t.Fatal("no Result")
	}
	if !h.dirty.Load() {
		t.Error("a priced request did not mark the state changed")
	}
}

// hostWithThreads is a Host at path with one priced request on each session, each a minute
// after the one before, so the sessions' threads are ordered oldest to newest.
func hostWithThreads(t *testing.T, path string, sessions ...string) *Host {
	t.Helper()
	at := time.Now().Add(-time.Hour)
	h := New(Options{SnapshotPath: path, Now: func() time.Time { return at }})
	t.Cleanup(func() { _ = h.Close() })
	for _, s := range sessions {
		at = at.Add(time.Minute)
		pctx := request(t, h, s, "/v1/messages", clientBody("hi"), &operator{fwd: forwardedBody("hi"), ops: []accountant.Operation{pruneOp()}}, 200, coldUsage())
		if _, ok := h.Compute(pctx); !ok {
			t.Fatalf("%s: no Result", s)
		}
	}
	return h
}

// Over snapshotMaxBytes the threads seen longest ago are left out of the file, and what is kept is
// a snapshot the library itself restores. The cap is on the file, whose state is base64, not on the
// raw state. One WARN per crossing.
func TestSnapshot_OverTheCapDropsTheOldestThreads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accountant-state.json")
	h := hostWithThreads(t, path, "s-old", "s-mid", "s-new")
	full, err := h.rec.Trackers.Snapshot()
	if err != nil {
		t.Fatal(err)
	}

	logs := captureWarn(t)
	prev := snapshotMaxBytes
	// A file cap whose state budget is 1 to 3 bytes short of the full state: one thread too many.
	snapshotMaxBytes = base64.StdEncoding.EncodedLen(len(full)-3) + snapshotFileOverhead
	t.Cleanup(func() { snapshotMaxBytes = prev })
	if b := snapshotStateBudget(snapshotMaxBytes); b >= len(full) || b < len(full)-3 {
		t.Fatalf("state budget %d for a %d-byte state", b, len(full))
	}
	for i := 0; i < 3; i++ {
		if err := h.save(); err != nil {
			t.Fatalf("save over the cap: %v", err)
		}
	}
	if n := strings.Count(logs.String(), "over its size limit"); n != 1 {
		t.Errorf("%d WARNs for three saves over the cap, want 1:\n%s", n, logs)
	}
	// The logged limit is the state budget that triggered the trim (raw bytes), not the file cap
	// (base64 bytes plus overhead): bytes must be over limit, and fileLimit must be the file cap.
	if logged, bytes := logIntField(t, logs, "limit"), logIntField(t, logs, "bytes"); logged >= bytes {
		t.Errorf("logged limit=%d, bytes=%d: the limit that triggered a trim must be under bytes", logged, bytes)
	}
	if got := logIntField(t, logs, "fileLimit"); got != snapshotMaxBytes {
		t.Errorf("logged fileLimit=%d, want snapshotMaxBytes=%d", got, snapshotMaxBytes)
	}

	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() > int64(snapshotMaxBytes) {
		t.Fatalf("the saved file is %d bytes, over the %d cap", fi.Size(), snapshotMaxBytes)
	}

	again := New(Options{SnapshotPath: path}) // restores through the library's own Restore
	t.Cleanup(func() { _ = again.Close() })
	if strings.Contains(logs.String(), "not usable") {
		t.Fatalf("the trimmed file did not restore:\n%s", logs)
	}
	state, err := again.rec.Trackers.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(state) > snapshotStateBudget(snapshotMaxBytes) {
		t.Errorf("restored state is %d bytes, over the %d budget", len(state), snapshotStateBudget(snapshotMaxBytes))
	}
	if strings.Contains(string(state), "s-old") {
		t.Error("the oldest thread was kept")
	}
	for _, s := range []string{"s-mid", "s-new"} {
		if !strings.Contains(string(state), s) {
			t.Errorf("thread %s was dropped, want it kept", s)
		}
	}
	// The host's memory still holds every thread: only the file was trimmed.
	if mem, _ := h.rec.Trackers.Snapshot(); !strings.Contains(string(mem), "s-old") {
		t.Error("the oldest thread left memory too")
	}
}

// A snapshot format this code does not know is never trimmed by guessing: the file is removed, so
// a restart starts fresh.
func TestTrimSnapshot_UnknownVersionIsRefused(t *testing.T) {
	for _, in := range []string{`{"version":2,"threads":[]}`, `{"version":1}`, `not json`, `{"version":1,"threads":[1]}`} {
		if _, _, err := trimSnapshot([]byte(in), 1<<20); err == nil {
			t.Errorf("trimSnapshot(%s) = no error, want a refusal", in)
		}
	}
}

func TestSnapshot_UntrimmableOverTheCapRemovesTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accountant-state.json")
	h := hostWithThreads(t, path, "s1")
	if err := h.save(); err != nil {
		t.Fatal(err)
	}
	logs := captureWarn(t)
	prevMax, prevTrim := snapshotMaxBytes, trimSnapshotFn
	snapshotMaxBytes = 10
	trimSnapshotFn = func([]byte, int) ([]byte, int, error) {
		return nil, 0, fmt.Errorf("snapshot version 2, can trim only 1")
	}
	t.Cleanup(func() { snapshotMaxBytes, trimSnapshotFn = prevMax, prevTrim })
	for i := 0; i < 2; i++ {
		if err := h.save(); err != nil {
			t.Fatalf("save: %v", err)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the old file is still there (err %v), want it removed", err)
	}
	if n := strings.Count(logs.String(), "could not be trimmed"); n != 1 {
		t.Errorf("%d WARNs for two saves, want 1:\n%s", n, logs)
	}
	// Same fix on the untrimmable path: limit is the (tiny) state budget that triggered the
	// removal, not the file cap, and fileLimit carries the file cap.
	if logged, bytes := logIntField(t, logs, "limit"), logIntField(t, logs, "bytes"); logged >= bytes {
		t.Errorf("logged limit=%d, bytes=%d: the limit that triggered a trim must be under bytes", logged, bytes)
	}
	if got := logIntField(t, logs, "fileLimit"); got != snapshotMaxBytes {
		t.Errorf("logged fileLimit=%d, want snapshotMaxBytes=%d", got, snapshotMaxBytes)
	}
}
