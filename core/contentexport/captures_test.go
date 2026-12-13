package contentexport

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/session"
	"github.com/rossoctl/cortex/core/session/archive"
)

// conversation appends n model calls to id whose requests grow as a conversation's do, so the
// archive shares their blocks, with a key to redact, a marked phrase and a listed client in some.
func conversation(s *session.Store, id string, n int) {
	var msgs []string
	for i := range n {
		text := fmt.Sprintf("turn %d of %s: %s", i, id, strings.Repeat("words of the conversation ", 8))
		switch i % 4 {
		case 1:
			text += " the key is " + testKey
		case 2:
			text += " Example Confidential"
		case 3:
			text += " for Globex Corporation"
		}
		msgs = append(msgs, fmt.Sprintf(`{"role":"user","content":[{"type":"text","text":%q}]}`, text))
		req := `{"model":"claude-x","messages":[` + strings.Join(msgs, ",") + `]}`
		callAt(s, id, fmt.Sprint("r", i), "gw.example.net", req, fmt.Sprintf(`{"content":[{"type":"text","text":"answer %d"}]}`, i))
		msgs = append(msgs, fmt.Sprintf(`{"role":"assistant","content":[{"type":"text","text":"answer %d"}]}`, i))
	}
}

// oneByOne is how an export read captures before archive.Captures: each with Capture, alone.
func oneByOne(a *archive.Archive, id string, _ []uint64) captureFunc {
	return func(seq uint64) (*model.RequestCapture, bool, error) { return a.Capture(id, seq) }
}

// THE POINT: an export, and its label check, read the same captures through archive.Captures as
// they did one by one, so they write the same bytes and find the same labels, redacted or raw.
func TestWrite_TheSameExportAsCaptureByCapture(t *testing.T) {
	a := withArchive(t, func(s *session.Store) {
		conversation(s, sessA, 12)
		conversation(s, sessB, 5)
	})
	cfg := testConfig(t)
	cfg.ListDir = writeLists(t, map[string]string{markersFile: "Example Confidential\n", clientsFile: "Globex Corporation\n"})
	for _, raw := range []bool{false, true} {
		f := Filter{Sessions: []string{sessA, sessB}, Identity: cfg, Raw: raw}
		export := func() ([]byte, Stats, ScanResult) {
			var out bytes.Buffer
			st, err := Write(a, &out, f)
			if err != nil {
				t.Fatal(err)
			}
			res, err := Scan(context.Background(), a, f)
			if err != nil {
				t.Fatal(err)
			}
			return out.Bytes(), st, res
		}
		got, gotSt, gotRes := export()
		func() {
			defer func(f func(*archive.Archive, string, []uint64) captureFunc) { sessionCaptures = f }(sessionCaptures)
			sessionCaptures = oneByOne
			want, wantSt, wantRes := export()
			if !bytes.Equal(got, want) {
				t.Errorf("raw %v: the export differs from one that read each capture alone", raw)
			}
			if !reflect.DeepEqual(gotSt, wantSt) || !reflect.DeepEqual(gotRes, wantRes) {
				t.Errorf("raw %v: stats %+v and labels %+v, want %+v and %+v", raw, gotSt, gotRes, wantSt, wantRes)
			}
		}()
		if lines := bytes.Count(got, []byte("\n")); lines != 17 {
			t.Fatalf("raw %v: %d lines, want 17: the fixture no longer tests much", raw, lines)
		}
		if len(gotRes.Sessions[sessA].Labels) < 2 {
			t.Fatalf("raw %v: labels %v: the fixture no longer labels", raw, gotRes.Sessions[sessA].Labels)
		}
	}
}

// An export and a label check read every capture through ONE archive.Captures per session,
// planned with each capture they read, so it reads each segment once for all of them. From the
// change that made it so: they read each with Capture, which reads its segment from the start
// twice for each.
func TestWrite_ReadsASessionsCapturesThroughOnePlan(t *testing.T) {
	a := withArchive(t, func(s *session.Store) {
		conversation(s, sessA, 6)
		conversation(s, sessB, 3)
	})
	cfg := testConfig(t)
	cfg.ListDir = writeLists(t, map[string]string{clientsFile: "Globex Corporation\n"})
	f := Filter{Sessions: []string{sessA, sessB}, Identity: cfg}
	defer func(f func(*archive.Archive, string, []uint64) captureFunc) { sessionCaptures = f }(sessionCaptures)
	inner := sessionCaptures
	for _, run := range []struct {
		name string
		do   func() error
	}{
		{"Write", func() error { _, err := Write(a, &bytes.Buffer{}, f); return err }},
		{"Scan", func() error { _, err := Scan(context.Background(), a, f); return err }},
	} {
		plans := map[string]int{}
		reads := 0
		sessionCaptures = func(a *archive.Archive, id string, seqs []uint64) captureFunc {
			plans[id]++
			c := inner(a, id, seqs)
			return func(seq uint64) (*model.RequestCapture, bool, error) {
				reads++
				if !slices.Contains(seqs, seq) {
					t.Errorf("%s read seq %d of %s, which its plan %v does not hold", run.name, seq, id, seqs)
				}
				return c(seq)
			}
		}
		if err := run.do(); err != nil {
			t.Fatal(err)
		}
		if plans[sessA] != 1 || plans[sessB] != 1 || len(plans) != 2 {
			t.Errorf("%s planned %v, want one plan for each session", run.name, plans)
		}
		if reads != 2*(6+3) {
			t.Errorf("%s read %d captures through the plans, want %d: each call's request and response", run.name, reads, 2*(6+3))
		}
	}
}
