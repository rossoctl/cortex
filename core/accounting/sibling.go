package accounting

import (
	"encoding/json"
	"sort"
	"time"

	"github.com/rossoctl/accountant/host/record"
)

// siblingWire is siblingStore's snapshot wire type, re-exported under this package's own name:
// snapshot.go's snapshotFile.Siblings field keeps its JSON shape unchanged by this adoption
// (accountant#184's SiblingWire uses the same field tags: at/model/fwd/bps/ttl).
type siblingWire = record.SiblingWire

// trimSiblingsWire returns in with the entries seen longest ago left out, so its own marshaled
// JSON is at most max bytes: Export's own bound (10,000 entries, each holding a whole forwarded
// Body) does not by itself keep the snapshot file under snapshotMaxBytes (review finding on PR
// #2275). It keeps the newest entries; dropped is how many it left out. Each entry's own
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
				continue // defensive; Export's own siblingWire values always marshal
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
