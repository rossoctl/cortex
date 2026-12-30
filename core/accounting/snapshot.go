package accounting

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/rossoctl/accountant/host/snapshot"
)

// snapshotEvery is how often the Tracker state is saved while the process runs. A SIGKILL loses
// at most this much state; Close saves the rest.
const snapshotEvery = 60 * time.Second

// snapshotMaxAge is the oldest snapshot Restore accepts. No provider cache lives longer than 1h,
// so older state can only price a cache that has expired (design §5.4; the proxy refuses the
// same).
const snapshotMaxAge = time.Hour

// snapshotMaxBytes caps the saved file. The library writes every thread it holds, up to its
// 10,000-thread cap and with no age limit, so on a laptop the file grows for weeks; at the cap it
// can pass 300 MB, rewritten and synced on every save (rossoctl/accountant#88 asks for a cutoff).
// Past this size the threads seen longest ago are left out of the file (trimSnapshot); they stay
// in memory, so only a restart forgets them, and a thread that old has most likely no live cache
// left. If the format is one trimSnapshot does not know, the file is removed instead and a restart
// starts fresh. A var so a test can lower it.
var snapshotMaxBytes = 20 << 20 // 20 MiB

// snapshotFileOverhead is what the file holds besides the encoded state: accountant/host/snapshot's
// own JSON object and keys (savedAt, format, state, extra) plus the one "siblings" key nested
// inside extra, with room to spare.
const snapshotFileOverhead = 192

// snapshotStateBudget is the most state bytes that fit a file of fileMax bytes. The file carries the
// state as base64, a third larger than the state, so the state budget is three quarters of what is
// left after the overhead; budgeting the raw state against fileMax would let the file reach 4/3 of
// the cap.
func snapshotStateBudget(fileMax int) int {
	return base64.StdEncoding.DecodedLen(max(0, fileMax-snapshotFileOverhead))
}

// trimSnapshotFn is trimSnapshot, a var so a test can reach the fallback for a format it cannot
// trim (the library writes only the version trimSnapshot knows).
var trimSnapshotFn = trimSnapshot

// snapshotExtraKey is Payload.Extra's key for the sibling store: hashes, sizes, times and
// lifetimes only, no content (R2), so a sibling known before a restart is still known after one
// (context-guru#1603). accountant/host/snapshot never reads inside Extra's values (its own doc
// comment); this package owns the key name and the shape under it.
const snapshotExtraKey = "siblings"

// saveLoop saves the state every snapshotEvery until Close.
func (h *Host) saveLoop() {
	defer h.saver.Done()
	t := time.NewTicker(snapshotEvery)
	defer t.Stop()
	for {
		select {
		case <-h.stop:
			return
		case <-t.C:
			// Nothing changed since the last save: skip it, and the tracker lock with it (the
			// library holds that lock for the whole marshal).
			if !h.dirty.Swap(false) {
				continue
			}
			if err := h.save(); err != nil {
				h.dirty.Store(true) // try again next tick
				slog.Warn("accounting: could not save the accountant state", "path", h.snapshotPath, "error", err)
			}
		}
	}
}

// save writes the snapshot through accountant/host/snapshot.Save, which does the atomic
// temp-file-then-rename dance (synced before the rename, mode 0600: the state holds no content,
// but it holds session ids) every host built on accountant needs, instead of each writing it by
// hand (accountant#150).
//
// The siblings are budgeted BEFORE the tracker state, not after (review finding): the state
// reaches snapshotMaxBytes on ordinary long-running use (snapshotMaxBytes's own doc comment), and
// trimSnapshot packs it right up to whatever budget it is given, so a state-first order would
// starve the siblings of almost every byte as soon as the state is over the cap — the steady
// state the cap exists for, not a corner case. export already keeps only entries a breakpoint
// could still credit (siblingOneHourTTL), which bounds them to about an hour of activity rather
// than by thread count; siblingsShareCap below is a second, hard bound (half the file) in case
// even that is large.
//
// The size cap and the trim itself stay here, not in the shared package: trimming means
// understanding the payload's own internal shape (which thread is oldest, which sibling entry is
// largest), which accountant/host/snapshot deliberately does not have (its own doc comment). It
// only carries the bytes a host hands it.
func (h *Host) save() error {
	now := h.now()
	siblings := h.rec.Siblings.Export(now)
	siblingsRaw, serr := json.Marshal(siblings)
	if serr != nil {
		return serr
	}
	siblingsShareCap := max(0, (snapshotMaxBytes-snapshotFileOverhead)/2)
	if len(siblingsRaw) > siblingsShareCap {
		trimmed, dropped := trimSiblingsWire(siblings, siblingsShareCap)
		if !h.siblingsTooBig {
			h.siblingsTooBig = true
			slog.Warn("accounting: the sibling store is over its share of the snapshot's size limit; the siblings seen longest ago are left out of the saved file",
				"path", h.snapshotPath, "bytes", len(siblingsRaw), "limit", siblingsShareCap, "siblingsLeftOut", dropped)
		}
		siblings = trimmed
		if siblingsRaw, serr = json.Marshal(siblings); serr != nil {
			return serr
		}
	} else {
		h.siblingsTooBig = false
	}

	state, err := h.rec.Trackers.Snapshot()
	if err != nil {
		return err
	}
	stateBudget := base64.StdEncoding.DecodedLen(max(0, snapshotMaxBytes-snapshotFileOverhead-len(siblingsRaw)))
	if len(state) > stateBudget {
		trimmed, dropped, terr := trimSnapshotFn(state, stateBudget)
		if terr != nil {
			// A format this code does not know: no guess at its shape. Remove the old file so a
			// restart does not load out-of-date state; the restart starts fresh.
			if !h.snapshotTooBig {
				h.snapshotTooBig = true
				slog.Warn("accounting: the accountant state is too large to save and could not be trimmed; a restart will start fresh",
					"path", h.snapshotPath, "bytes", len(state), "limit", stateBudget, "fileLimit", snapshotMaxBytes, "error", terr)
			}
			if err := os.Remove(h.snapshotPath); err != nil && !os.IsNotExist(err) {
				return err
			}
			return nil
		}
		// WARN once per crossing, not on every save: the periodic save runs every minute.
		if !h.snapshotTooBig {
			h.snapshotTooBig = true
			slog.Warn("accounting: the accountant state is over its size limit; the threads seen longest ago are left out of the saved file",
				"path", h.snapshotPath, "bytes", len(state), "limit", stateBudget, "fileLimit", snapshotMaxBytes, "threadsLeftOut", dropped)
		}
		state = trimmed
	} else {
		h.snapshotTooBig = false
	}
	payload := snapshot.Payload{
		SavedAt: now.UTC(),
		State:   state,
		Extra:   map[string]json.RawMessage{snapshotExtraKey: siblingsRaw},
	}
	return snapshot.Save(h.snapshotPath, payload)
}

// restore loads the saved state. A missing file is a first start and says nothing. A corrupt or
// stale one starts fresh with one WARN: the figures it would give are wrong or expired, and
// accounting fails open.
func (h *Host) restore() {
	p, err := snapshot.Load(h.snapshotPath)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		slog.Warn("accounting: could not read the accountant state; starting fresh", "path", h.snapshotPath, "error", err)
		return
	}
	if err := h.restoreFrom(p); err != nil {
		slog.Warn("accounting: the saved accountant state is not usable; starting fresh", "path", h.snapshotPath, "error", err)
	}
}

func (h *Host) restoreFrom(p snapshot.Payload) error {
	if p.SavedAt.IsZero() {
		return fmt.Errorf("no savedAt")
	}
	age := p.Age(h.now())
	if age < 0 {
		return fmt.Errorf("saved %s in the future (the clock stepped back?): the state's age is unknown", (-age).Round(time.Second))
	}
	if age > snapshotMaxAge {
		return fmt.Errorf("saved %s ago, older than %s: every cache it describes has expired", age.Round(time.Second), snapshotMaxAge)
	}
	if err := h.rec.Trackers.Restore(p.State); err != nil {
		return err
	}
	var siblings map[string]map[string]siblingWire
	if raw, ok := p.Extra[snapshotExtraKey]; ok {
		if err := json.Unmarshal(raw, &siblings); err != nil {
			return fmt.Errorf("siblings: %w", err)
		}
	}
	h.rec.Siblings.Import(siblings, h.now())
	return nil
}
