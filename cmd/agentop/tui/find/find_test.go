package find_test

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"

	"github.com/rossoctl/cortex/cmd/agentop/tui/find"
)

func TestContains(t *testing.T) {
	for _, tc := range []struct {
		text, q string
		want    bool
	}{
		{"api.Anthropic.com", "anthropic", true},
		{"req", "REQ", true},
		{"resp", "req", false},
		{"anything", "", false},
		{"", "x", false},
		{"İstanbul", "istanbul", true},
	} {
		if got := find.Contains(tc.text, tc.q); got != tc.want {
			t.Errorf("Contains(%q, %q) = %v, want %v", tc.text, tc.q, got, tc.want)
		}
	}
}

// TestRanges pins columns, not bytes: a wide rune is two columns, and "İ" lowers to two
// runes under strings.ToLower — an offset taken from that string would be one column off
// for every İ before the match.
func TestRanges(t *testing.T) {
	for _, tc := range []struct {
		text, q string
		want    []find.Range
	}{
		{"abcABC", "b", []find.Range{{1, 2}, {4, 5}}},
		{"aaaa", "aa", []find.Range{{0, 2}, {2, 4}}},
		{"日本語テキスト", "テキ", []find.Range{{6, 10}}},
		{"xİy", "y", []find.Range{{2, 3}}},
		{"İstanbul", "istanbul", []find.Range{{0, 8}}},
		{"abc", "", nil},
		{"ab", "abc", nil},
		{"abc", "z", nil},
	} {
		if got := find.Ranges(tc.text, tc.q); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("Ranges(%q, %q) = %v, want %v", tc.text, tc.q, got, tc.want)
		}
	}
}

// TestHighlight_KeepsTheColorsEitherSide: a highlight inside colored text restyles the
// range and leaves the text before and after it in the colors it had.
func TestHighlight_KeepsTheColorsEitherSide(t *testing.T) {
	restore := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(restore) })

	red := lipgloss.NewStyle().Foreground(lipgloss.Color("#ff0000"))
	blue := lipgloss.NewStyle().Foreground(lipgloss.Color("#0000ff"))
	hl := lipgloss.NewStyle().Background(lipgloss.Color("#00ff00"))
	colored := red.Render("abc defghi") + " " + blue.Render("jkl")

	out := find.Highlight(colored, []find.Styled{{Range: find.Range{Start: 5, End: 8}, Style: hl}})
	if got, want := ansi.Strip(out), ansi.Strip(colored); got != want {
		t.Fatalf("highlight changed the text: %q, want %q", got, want)
	}
	for _, want := range []string{hl.Render("efg"), red.Render("hi"), blue.Render("jkl")} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q: %q", want, out)
		}
	}
	if got := find.Highlight(colored, nil); got != colored {
		t.Errorf("no spans changed the string: %q", got)
	}
}

// TestHighlight_IsLinearInTheLine: one JSON string value is one line, and a common word can
// occur in it thousands of times. lipgloss.StyleRanges re-cut the string from its start for
// every range, which took 1.5s on a 36KB line — per keystroke, in message detail.
//
// GROWTH, NOT A TIME, for the reason TestSearchDoc_RenderIsLinearInALongLine gives: CI's -race
// is ~20x slower than a laptop. And the same method (#2176): eight times the line is about eight
// times the work when Highlight is linear and about sixty-four when it is quadratic, so a bound
// of 24 sits about 3x above the one and well below the other. The two sizes are timed in turn,
// best of 5 each, so both see the same load, and the ratio is logged on every run.
func TestHighlight_IsLinearInTheLine(t *testing.T) {
	restore := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(restore) })

	hl := lipgloss.NewStyle().Background(lipgloss.Color("#00ff00"))
	type input struct {
		plain, line string
		spans       []find.Styled
	}
	build := func(n int) input {
		plain := strings.Repeat("filler words here ", n)
		in := input{plain: plain, line: lipgloss.NewStyle().Foreground(lipgloss.Color("#ff0000")).Render(plain)}
		for _, r := range find.Ranges(plain, "filler") {
			in.spans = append(in.spans, find.Styled{Range: r, Style: hl})
		}
		return in
	}
	// A call too quick for the clock is repeated: Windows' clock moves in steps of 0.5 ms to
	// 15.6 ms, near the small line's time there. Each sample runs Highlight as many times as make
	// it last least and counts the time per call. The ratio is of times per call, so it is the
	// same either way.
	highlight := func(in input, n int) time.Duration {
		start := time.Now()
		for range n {
			if out := find.Highlight(in.line, in.spans); ansi.Strip(out) != in.plain {
				t.Fatal("the text changed")
			}
		}
		return time.Since(start) / time.Duration(n) // timing: measures how the cost scales
	}
	// 20 ms, or 4 steps of the clock when those are longer (Windows' 15.6 ms; see sampleFor in
	// core/redact/content's bench_test.go): a sample of one or two steps can read 0s.
	least := max(20*time.Millisecond, 4*clockStep())
	calls := func(in input) (n int, took time.Duration) {
		for n = 1; ; n *= 2 {
			if took = highlight(in, n); took*time.Duration(n) >= least || n >= 1<<16 {
				return n, took
			}
		}
	}
	smallIn, largeIn := build(250), build(2000)
	ns, small := calls(smallIn) // the first sample of each
	nl, large := calls(largeIn)
	for range 4 {
		small = min(small, highlight(smallIn, ns))
		large = min(large, highlight(largeIn, nl))
	}
	growth := float64(large) / float64(max(small, time.Nanosecond))
	t.Logf("8x the line took %.1fx the time (%v → %v)", growth, small, large)
	if growth > 24 {
		t.Errorf("8x the line took %.1fx the time (%v → %v): Highlight is not linear", growth, small, large)
	}
}

// clockStep is the longest of three steps of time.Now: how far it jumps when it moves.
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

// TestHighlight_SuppressesColorsInsideARangeAndRestoresThemAfter: a color that starts inside
// a highlight is held back until the highlight ends, then put in force, so the highlight is
// drawn whole and what follows it keeps the color it would have had.
func TestHighlight_SuppressesColorsInsideARangeAndRestoresThemAfter(t *testing.T) {
	restore := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(restore) })

	red := lipgloss.NewStyle().Foreground(lipgloss.Color("#ff0000"))
	hl := lipgloss.NewStyle().Background(lipgloss.Color("#00ff00"))
	styled := "ab" + red.Render("cdef")
	out := find.Highlight(styled, []find.Styled{{Range: find.Range{Start: 1, End: 3}, Style: hl}})
	if !strings.Contains(out, hl.Render("bc")) {
		t.Errorf("the highlight is not drawn whole: %q", out)
	}
	if !strings.Contains(out, red.Render("def")) {
		t.Errorf("the color that began inside the highlight was not restored after it: %q", out)
	}
	if got := ansi.Strip(out); got != "abcdef" {
		t.Errorf("text = %q", got)
	}
}

// TestHighlight_AtTheEndAndOnWideRunes: a range that runs to the end of the string is
// closed, and columns count a wide rune as two.
func TestHighlight_AtTheEndAndOnWideRunes(t *testing.T) {
	restore := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(restore) })

	hl := lipgloss.NewStyle().Background(lipgloss.Color("#00ff00"))
	out := find.Highlight("日本語テキスト", []find.Styled{{Range: find.Range{Start: 6, End: 14}, Style: hl}})
	if want := "日本語" + hl.Render("テキスト"); out != want {
		t.Errorf("out = %q, want %q", out, want)
	}
}
