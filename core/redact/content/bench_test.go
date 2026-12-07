package content

import (
	"encoding/json"
	"runtime"
	"strings"
	"testing"
	"time"
)

// LINEAR TIME. Each input repeats one rule's trigger, or a near miss of its pattern. A rule that
// rescans from every trigger is quadratic on such an input. The test does not use an absolute
// bound, which a slow or loaded CI machine (or -race) breaks: it times each input at n and at
// 8n bytes on the same machine, as TestSearchDoc_RenderIsLinearInALongLine does (#2176). A
// linear rule takes about 8 times as long at 8n; a quadratic one, 64. The bound, 24, is far from
// both, so a loaded runner does not fail a linear rule and a quadratic one cannot pass. See
// growth for how the two sizes are timed: by the thread's own CPU work, so the time a loaded
// machine keeps the test waiting for a CPU does not count.
//
// THE RATIO IS OF THE REAL INPUTS' GROWTH: an input of repeated pieces is cut to whole pieces, so
// its two sizes need not be 8 times apart. "cookie lists", lines of 4,097 bytes, was 4,097 and
// 61,455 bytes, 15 times apart: linear, it read x16, and x23.4 under load, against the bound of
// 24. growth scales the ratio to 8 times the input (normalized), so each case is judged on what
// its input really grew by.
//
// n IS 8 KiB, not the 16 KiB it was, and not the 64 KiB it was before that: the ratio the test
// checks is the same at any size, and each halving takes about 30s off this test under CI's
// -race (8x at 64 KiB, best of 5, was about 6 minutes).
func TestLinearOnAdversarialInput(t *testing.T) {
	const n = 8 << 10
	rep := func(s string, size int) string { return strings.Repeat(s, size/len(s)) }
	r := func(s string) func(int) string { return func(size int) string { return rep(s, size) } }
	// under sizes a case whose work depends on a 64 KiB limit so that BOTH sizes are under it: one
	// whose END line comes last (a block's quotes are only checked when its END line is within
	// endLineWindow) and one that is a single base64 run (decoded only up to maxEncodedRun; "-"
	// and "_" are base64 too, so "pass" and "sk-ghp_..." repeated are one run). A case that
	// crosses a limit between its two sizes does that work at the small size only, so a
	// quadratic regression in it would show as growth below 8, and pass.
	under := func(size int) int { return size / 4 }
	if limit := min(endLineWindow, maxEncodedRun); under(8*n)+512 > limit {
		t.Fatalf("under(8n) = %d is not under the 64 KiB limits (%d)", under(8*n), limit)
	}
	// The JWT case CROSSES the jwt rule's span, and cannot avoid it: inside the span at both sizes
	// (2 and 16 KiB) the correct rule itself reached x24. A regression that scans each "eyJ" to
	// the span is capped by the span at the large size, so it grows less the closer the small
	// size is to the span: x17 at 16 and 128 KiB, x126 at 4 and 32 KiB. So the small size is
	// kept a quarter of the span or less, and this is the one crossing the test keeps on purpose.
	jwtIn := func(size int) string { return rep("eyJ", 2*under(size)) }
	if js, jl := len(jwtIn(n)), len(jwtIn(8*n)); js > jwt.span/4 || jl <= jwt.span {
		t.Fatalf("jwt starts: small %d must be at most a quarter of the span %d and large %d past it", js, jwt.span, jl)
	}
	for name, in := range map[string]func(int) string{
		"scheme separators":   r("://"),
		"user info no at":     r("a://b:c"),
		"long user info":      func(size int) string { return "x://" + rep("u", under(size)) + ":" + rep("p", under(size)) },
		"keyword assignments": r("password="),
		"keyword words":       func(size int) string { return rep("pass", under(size)) },
		"keyword long value":  func(size int) string { return "password=" + rep("a=", size) },
		"quoted values":       r(`password="`),
		"cookies":             r("Cookie: a=b; "),
		"cookie lists":        r("Cookie: " + strings.Repeat("a=b;", 1022) + "\n"),
		"armor header quotes": func(size int) string {
			return "-----" + "BEGIN PGP " + "PRIVATE KEY BLOCK-----\n" + rep(`Comment: \"x\" \"y\"`+"\n", under(size)) + "-----END PGP PRIVATE KEY BLOCK-----"
		},
		// One header line full of bare quotes: each quote must not rescan the line.
		"bare quotes on one header line": func(size int) string {
			return pgpBegin + "\nComment: " + rep(`"`, under(size)) + "\n\n" + pgpEnd
		},
		"a\" on one header line": func(size int) string {
			return pgpBegin + "\nComment: " + rep(`a"`, under(size)) + "\n\n" + pgpEnd
		},
		// Many blocks with a quoted header: the END search must not restart for each one. Its cost
		// with the restart is capped by the window per block, so past the window it grows about 4
		// times the input's 8 (x25 to x29 here), not 64: a best-effort catch at the bound of 24.
		"many quoted blocks":           r(pgpBegin + "\nComment: \"x\n"),
		"many quoted blocks, raw JSON": r(pgpBegin + `\nComment: \"x\n`),
		"many quoted blocks, END at end": func(size int) string {
			size = under(size)
			return rep(pgpBegin+"\nComment: \"x\n", size) + "\n" + pgpEnd
		},
		// Many blocks with a bare-quoted header on one long line, then a bad line: each block must
		// not search the rest of the line again.
		"blocks with bare quotes on one line": func(size int) string {
			return rep(pgpBegin+`Comment: "y `, under(size)) + "\n\"bad\"\n" + pgpEnd
		},
		// A BEGIN inside each block's header line: the END search restarts behind its range.
		"blocks inside header lines": r(pgpBegin + "\nComment: \"x " + pgpBegin + `Comment: \"y ` + "\n"),
		"blocks inside header lines, END at end": func(size int) string {
			size = under(size)
			return rep(pgpBegin+"\nComment: \"x "+pgpBegin+`Comment: \"y `+"\n", size) + pgpEnd
		},
		"many raw-JSON blocks, END at end": func(size int) string {
			size = under(size)
			return rep(pgpBegin+`\nComment: \"x\n`, size) + `\n` + pgpEnd
		},
		"key headers": r("-----" + "BEGIN RSA " + "PRIVATE KEY-----"),
		"key headers and end": func(size int) string {
			return rep("-----"+"BEGIN RSA "+"PRIVATE KEY-----", under(size)) + "-----END RSA PRIVATE KEY-----"
		},
		"key footers": r("-----END "),
		"armor headers": func(size int) string {
			return "-----" + "BEGIN PGP " + "PRIVATE KEY BLOCK-----\n" + rep("Comment: <x>\n", size)
		},
		"bearers":           r("Bearer "),
		"authorizations":    r("authorization:"),
		"digests":           r("Digest x=1, "),
		"jwt starts":        jwtIn,
		"provider prefixes": func(size int) string { return rep("sk-ghp_AKIAxox", under(size)) },
		"one base64 run":    func(size int) string { return rep("A", under(size)) },
		"base64 lines":      r(strings.Repeat("Q", 70) + "\n"),
		"curl flags":        r("curl -u "),
		"docker logins":     r("docker login "),
		"mysql commands":    r("mysql -u "),
		"command prose":     r("run curl with care, then docker login and mysql later "),
		"password flags":    r("--password --token "),
		"piped quotes":      r("'|convertto-securestring"),
		"rejected values":   r("auth_url=https://x.example.io/a?b=c "),
		// Query strings in values: each override may rescan only within a total budget.
		"query marks in values":  r("key=?"),
		"query marks in a value": func(size int) string { return "key=" + rep("a?", size) },
		"rejected URLs": func(size int) string {
			// Its run of "a" is one base64 run, under maxEncodedRun at both sizes; its value after
			// "?" stays past the 4096-byte cap on a secret-shaped value at both.
			return "auth_url=https://x.example.io/" + rep("a", under(size)) + "?" + rep("password=", size)
		},
	} {
		smallIn, largeIn := in(n), in(8*n)
		small, large, ratio := growth(func() { redact(smallIn) }, func() { redact(largeIn) }, len(smallIn), len(largeIn), 8)
		t.Logf("%s: %v at %d bytes, %v at %d (x%.1f for 8 times the input; raw x%.1f)", name, small, len(smallIn), large, len(largeIn), ratio, raw(ratio, len(smallIn), len(largeIn), 8))
		if ratio > maxGrowth {
			t.Errorf("%s: %v at %d bytes but %v at %d, x%.1f for 8 times the input: not linear", name, small, len(smallIn), large, len(largeIn), ratio)
		}
	}
}

// maxGrowth bounds how much longer 8 times the input may take: about 3x above a linear rule's 8,
// and well below a quadratic one's 64 (#2176).
const maxGrowth = 24

// A PGP key block's BEGIN and END lines, assembled so no header appears in the source.
const (
	pgpBegin = "-----" + "BEGIN PGP " + "PRIVATE KEY BLOCK-----"
	pgpEnd   = "-----" + "END PGP " + "PRIVATE KEY BLOCK-----"
)

// growth times small and large IN TURN, five rounds, and returns the shortest time of each and
// large's over small's: the shortest is the least disturbed by the machine, and timing the two
// in turn lets both see the same load, where timing one five times and then the other would let
// a burst of load land on one size only (#2176). No retries: a ratio over the bound fails.
//
// THE RATIO IS OF THE THREAD'S OWN CPU WORK (threadWork), not of the wall clock: the time a
// loaded machine keeps the test waiting for a CPU does not count, and that time is what failed a
// linear rule on a busy laptop or runner. The test holds its thread while it measures, and the
// redactor runs on the caller's goroutine only. The wall times are still returned, for the log.
//
// A CALL TOO QUICK FOR THE CLOCK is repeated: Windows' clock moves in steps of 0.5 ms to 15.6 ms,
// so a 16 KiB input there times as 0s. Each sample runs its call as many times as make it last
// sampleFor's time on the wall clock, and counts the work per call. The ratio is of work per
// call, so a call repeated at one size and not the other compares the same thing.
//
// THE RATIO IS NORMALIZED to nominal times the input: the work's ratio times nominal over the
// inputs' real ratio, bl over bs bytes. An input cut to whole pieces may grow by more or less
// than its nominal factor, and is judged on what it really grew by. A test whose two inputs are
// not sizes of one input passes the same number for all three (1, 1, 1): its ratio is the work's.
func growth(small, large func(), bs, bl int, nominal float64) (ds, dl time.Duration, ratio float64) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	least := sampleFor(clockStep())
	ns, ds, ws := callsFor(small, least) // the first sample of each
	nl, dl, wl := callsFor(large, least)
	for range 4 {
		d, w := perCall(small, ns)
		ds, ws = min(ds, d), min(ws, w)
		d, w = perCall(large, nl)
		dl, wl = min(dl, d), min(wl, w)
	}
	return ds, dl, normalized(float64(wl)/float64(max(ws, 1)), bs, bl, nominal)
}

// normalized is a work ratio at bl bytes over bs scaled to nominal times the input.
func normalized(ratio float64, bs, bl int, nominal float64) float64 {
	return ratio * nominal * float64(max(bs, 1)) / float64(max(bl, 1))
}

// raw undoes normalized, for the logs: the work's own ratio.
func raw(ratio float64, bs, bl int, nominal float64) float64 {
	return ratio * float64(max(bl, 1)) / (nominal * float64(max(bs, 1)))
}

// Normalizing judges an input on its real growth: 15 times the input at x15 is x8 for 8 times,
// and an input exactly 8 times larger keeps its ratio.
func TestNormalized(t *testing.T) {
	for _, c := range []struct {
		ratio   float64
		bs, bl  int
		nominal float64
		want    float64
	}{
		{15, 4097, 61455, 8, 8},
		{24, 1000, 8000, 8, 24},
		{3, 1, 1, 1, 3},
		{16, 100, 400, 4, 16},
	} {
		if got := normalized(c.ratio, c.bs, c.bl, c.nominal); got < c.want-0.01 || got > c.want+0.01 {
			t.Errorf("normalized(%v, %d, %d, %v) = %v, want %v", c.ratio, c.bs, c.bl, c.nominal, got, c.want)
		}
		if back := raw(normalized(c.ratio, c.bs, c.bl, c.nominal), c.bs, c.bl, c.nominal); back < c.ratio-0.01 || back > c.ratio+0.01 {
			t.Errorf("raw(normalized(%v)) = %v", c.ratio, back)
		}
	}
}

// minSample is how long one timed sample lasts at least, on a fine clock.
const minSample = 20 * time.Millisecond

// sampleFor is how long one timed sample lasts at least on a clock that moves in steps of step:
// minSample, or 4 steps when those are longer. With a step of 15.6 ms (Windows when no program
// has asked for a finer one), a 20 ms sample is one or two steps: a sample of n calls that take
// 5 ms reads 15.6 ms and passes, and a later one of the same n reads 0s. On Linux the step is
// well under a microsecond, so the sample is minSample, as it was.
func sampleFor(step time.Duration) time.Duration { return max(minSample, 4*step) }

// A sample is minSample on a fine clock, as before, and 4 steps of a coarse one.
func TestSampleFor(t *testing.T) {
	for _, tc := range []struct{ step, want time.Duration }{
		{100 * time.Nanosecond, minSample},
		{500 * time.Microsecond, minSample},
		{5 * time.Millisecond, minSample},
		{15625 * time.Microsecond, 62500 * time.Microsecond},
	} {
		if got := sampleFor(tc.step); got != tc.want {
			t.Errorf("sampleFor(%v) = %v, want %v", tc.step, got, tc.want)
		}
	}
	if s := clockStep(); s <= 0 || s > time.Second {
		t.Errorf("clockStep() = %v", s)
	}
}

// clockStep is the longest of three steps of time.Now: how far it jumps when it moves. It is
// measured at each growth call, as a Windows program can change the clock's step at any time.
func clockStep() time.Duration {
	var step time.Duration
	for range 3 {
		t0 := time.Now()
		t1 := time.Now()
		for t1.Equal(t0) {
			t1 = time.Now()
		}
		step = max(step, t1.Sub(t0))
	}
	return step
}

// callsFor is how many calls of f last least, 1 for a slow call and doubled until enough for a
// quick one, and the time and work per call of the last try, which is a sample of n calls.
func callsFor(f func(), least time.Duration) (n int, took time.Duration, work int64) {
	for n = 1; ; n *= 2 {
		if took, work = perCall(f, n); took*time.Duration(n) >= least || n >= 1<<20 {
			return n, took, work
		}
	}
}

// perCall runs f n times and returns the wall time and the thread's work per call.
func perCall(f func(), n int) (time.Duration, int64) {
	start, w0 := time.Now(), threadWork()
	for range n {
		f()
	}
	w := threadWork() - w0
	return time.Since(start) / time.Duration(n), w / int64(n) // timing: measures how the cost scales with the input size
}

// wallWork is the wall clock in nanoseconds, where no thread CPU clock can be read.
func wallWork() int64 { return time.Now().UnixNano() }

// Benchmarks: raw bodies redacted whole, as text. Each reports its throughput (MB/s).

func benchText(b *testing.B, in string) {
	r := New()
	b.SetBytes(int64(len(in)))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		r.String(in)
	}
}

// textBody is a request body of about n bytes of prose, code and tool JSON, with no secret.
func textBody(n int) string {
	var b strings.Builder
	parts := []string{}
	for _, s := range falsePositiveCorpus() {
		enc, _ := json.Marshal(s) // quoted and escaped, control characters included
		parts = append(parts, string(enc))
	}
	b.WriteString(`{"messages":[`)
	for i := 0; b.Len() < n; i++ {
		b.WriteString(`{"role":"user","content":`)
		b.WriteString(parts[i%len(parts)])
		b.WriteString(`},`)
	}
	b.WriteString(`{"role":"user","content":"end"}]}`)
	return b.String()
}

// textBodyChecked is textBody, checked to be valid JSON before it is timed.
func textBodyChecked(b *testing.B, n int) string {
	body := textBody(n)
	if !json.Valid([]byte(body)) {
		b.Fatal("the benchmark body is not valid JSON")
	}
	return body
}

func BenchmarkText1MB(b *testing.B)        { benchText(b, textBodyChecked(b, 1<<20)) }
func BenchmarkText10MB(b *testing.B)       { benchText(b, textBodyChecked(b, 10<<20)) }
func BenchmarkImage10MB(b *testing.B)      { benchText(b, randomImageJSON(10<<20)) }
func BenchmarkImage40MB(b *testing.B)      { benchText(b, randomImageJSON(40<<20)) }
func BenchmarkImageLines10MB(b *testing.B) { benchText(b, randomImageJSON(10<<20, 76)) }
