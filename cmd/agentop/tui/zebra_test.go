package tui

import (
	"strconv"
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
)

// restoreZebra puts the stripe back as it was when the test started.
func restoreZebra(t *testing.T) {
	t.Helper()
	prev := zebraBg
	t.Cleanup(func() { zebraBg = prev })
}

// AGENTOP_ZEBRA wins over the setting, then on. A bad value is reported and ignored.
func TestApplyZebra(t *testing.T) {
	restoreZebra(t)
	for _, tc := range []struct {
		env, setting string
		on, wantErr  bool
	}{
		{on: true},
		{setting: "off"},
		{setting: " OFF "},
		{setting: "on", on: true},
		{env: "off", setting: "on"},
		{env: "on", setting: "off", on: true},
		{env: "stripes", setting: "off", wantErr: true},
		{env: "", setting: "false", on: true, wantErr: true},
	} {
		zebraBg = map[bool]lipgloss.TerminalColor{true: lipgloss.NoColor{}, false: colorZebraBg}[tc.on] // the opposite, so a no-op shows
		err := ApplyZebra(tc.env, tc.setting)
		if zebraOn() != tc.on || (err != nil) != tc.wantErr {
			t.Errorf("%+v: on %v, err %v", tc, zebraOn(), err)
		}
	}
}

// zebra: off reaches the panes: row 1 of the sessions table, a zebra row, is drawn on the
// stripe with the default and on the terminal's own background with zebra: off.
func TestZebraOff_SessionsTableHasNoStripe(t *testing.T) {
	withProfile(t, termenv.TrueColor)
	restoreZebra(t)
	r := lipgloss.NewStyle().Background(colorZebraBg).Render(" ")
	stripe := r[:strings.Index(r, " ")]
	if stripe == "" {
		t.Fatal("the stripe renders no escape under TrueColor")
	}
	for _, setting := range []string{"", "off"} {
		if err := ApplyZebra("", setting); err != nil {
			t.Fatal(err)
		}
		m := fitModel(t, paneSessions, 100, 24, nil)
		m.rebuildSessionsTable()
		const r = 1 // a zebra row
		if m.sessionsTbl.Cursor() == r {
			t.Fatalf("zebra %q: the cursor is on row %d", setting, r)
		}
		lines, first := tableLines(t, m.sessionsTbl, strings.TrimSpace(m.sessionsTbl.Rows()[0][0]))
		line := lines[first+r]
		if got, want := strings.Contains(line, stripe), setting == ""; got != want {
			t.Errorf("zebra %q: row %d on the stripe = %v, want %v: %q", setting, r, got, want, ansi.Strip(line))
		}
	}
}

// labOfColor is the Lab colour of a stripe deriveZebra returned: "#rrggbb", or an xterm index.
func labOfColor(t *testing.T, c lipgloss.TerminalColor) lab {
	t.Helper()
	s, ok := c.(lipgloss.Color)
	if !ok {
		t.Fatalf("stripe %#v is not a lipgloss.Color", c)
	}
	if l, ok := labOfHex(string(s)); ok {
		return l
	}
	i, err := strconv.Atoi(string(s))
	if err != nil || i < 16 || i > 255 {
		t.Fatalf("stripe %q is neither #rrggbb nor an xterm index 16-255", s)
	}
	return labOf(xterm256(i))
}

func mustLab(t *testing.T, h string) lab {
	t.Helper()
	l, ok := labOfHex(h)
	if !ok {
		t.Fatalf("bad hex %q", h)
	}
	return l
}

// The colour maths, end to end: a hex survives the round trip through Lab.
func TestLab_RoundTrips(t *testing.T) {
	for _, h := range []string{"#000000", "#ffffff", "#2b66c9", "#15151c", "#f3f4f6", "#fef49c"} {
		if got := mustLab(t, h).hex(); got != h {
			t.Errorf("%s: round trip gave %s", h, got)
		}
	}
	if _, ok := labOfHex("2b66c9"); ok {
		t.Error("a hex without # parsed")
	}
}

// On black and on white the derived stripe is the palette's own, so a terminal that answers on
// those backgrounds looks as before. On the 256-colour profile it is a faint step, never the
// background itself.
func TestDeriveZebra_BlackAndWhiteKeepThePalettesLook(t *testing.T) {
	for _, tc := range []struct{ bg, palette string }{{"#000000", colorZebraBg.Dark}, {"#ffffff", colorZebraBg.Light}} {
		got := labOfColor(t, deriveZebra(tc.bg, termenv.TrueColor))
		if d := deltaE(got, mustLab(t, tc.palette)); d > 0.5 {
			t.Errorf("%s TrueColor: stripe is ΔE %.1f from the palette's %s", tc.bg, d, tc.palette)
		}
		q := labOfColor(t, deriveZebra(tc.bg, termenv.ANSI256))
		if d := deltaE(q, mustLab(t, tc.bg)); d < 2.3 || d > 8 {
			t.Errorf("%s ANSI256: stripe is ΔE %.1f from the background, want a faint visible step", tc.bg, d)
		}
	}
}

// The case #2203 reported: macOS Terminal's Ocean, as the terminal reports it. Today's stripe is
// a heavy near-black band there. The derived one is darker than the blue, so the white text keeps
// its contrast, and much nearer to it than the old band. Under 256 colours too, and Pro's dark
// grey does not get termenv's heavy #5f5f5f.
func TestDeriveZebra_TintedBackgrounds(t *testing.T) {
	old := mustLab(t, "#080808") // termenv's 256-colour rounding of #15151C, what Ocean shows today
	for _, tc := range []struct {
		name, bg string
		p        termenv.Profile
		maxDE    float64
	}{
		{"Ocean", "#2b66c9", termenv.TrueColor, 5},
		{"Ocean", "#2b66c9", termenv.ANSI256, 15},
		{"Grass", "#13773d", termenv.ANSI256, 20},
		{"Man Page", "#fef49c", termenv.ANSI256, 15},
		{"Pro", "#1e1e1e", termenv.ANSI256, 8},
	} {
		b := mustLab(t, tc.bg)
		got := labOfColor(t, deriveZebra(tc.bg, tc.p))
		d := deltaE(got, b)
		if d < 2.3 || d > tc.maxDE {
			t.Errorf("%s %v: stripe is ΔE %.1f from the background, want 2.3 to %.0f", tc.name, tc.p, d, tc.maxDE)
		}
		if got.l >= b.l {
			t.Errorf("%s %v: stripe L* %.1f is not darker than the background's %.1f", tc.name, tc.p, got.l, b.l)
		}
		if tc.name == "Ocean" && d >= deltaE(old, b)/2 {
			t.Errorf("Ocean %v: stripe ΔE %.1f is not well under the old band's %.1f", tc.p, d, deltaE(old, b))
		}
	}
	if c := deriveZebra("#2b66c9", termenv.ANSI); c != colorZebraBg {
		t.Errorf("16 colours: got %#v, want the palette's stripe", c)
	}
}

// ApplyBackground asks only when an answer is used, picks the palette only when ApplyTheme left
// it to the terminal, and derives the stripe only from a real answer.
func TestApplyBackground(t *testing.T) {
	withProfile(t, termenv.ANSI256)
	restoreZebra(t)
	orig := lipgloss.HasDarkBackground()
	t.Cleanup(func() { lipgloss.SetHasDarkBackground(orig) })
	for _, tc := range []struct {
		name         string
		pick, stripe bool
		answer       termenv.Color
		asked        bool
		dark         bool // after, when pick
		derived      bool
	}{
		{name: "theme set, stripe off", answer: termenv.RGBColor("#2b66c9")},
		{name: "theme set, stripe on", stripe: true, answer: termenv.RGBColor("#2b66c9"), asked: true, derived: true},
		{name: "auto, Ocean", pick: true, stripe: true, answer: termenv.RGBColor("#2b66c9"), asked: true, dark: true, derived: true},
		{name: "auto, Solarized Light", pick: true, stripe: true, answer: termenv.RGBColor("#fdf6e3"), asked: true, derived: true},
		{name: "auto, stripe off", pick: true, answer: termenv.RGBColor("#fdf6e3"), asked: true},
		{name: "auto, no answer", pick: true, stripe: true, answer: termenv.ANSIColor(0), asked: true, dark: true},
		{name: "not a terminal", pick: true, stripe: true, asked: true},
	} {
		zebraBg = map[bool]lipgloss.TerminalColor{true: colorZebraBg, false: lipgloss.NoColor{}}[tc.stripe]
		before := !tc.dark
		lipgloss.SetHasDarkBackground(before) // the opposite, so a no-op shows
		asked := false
		ApplyBackground(tc.pick, func() termenv.Color { asked = true; return tc.answer })
		if asked != tc.asked {
			t.Errorf("%s: asked the terminal = %v, want %v", tc.name, asked, tc.asked)
		}
		wantDark := before
		if tc.pick && tc.answer != nil {
			wantDark = tc.dark
		}
		if lipgloss.HasDarkBackground() != wantDark {
			t.Errorf("%s: dark = %v, want %v", tc.name, lipgloss.HasDarkBackground(), wantDark)
		}
		_, derived := zebraBg.(lipgloss.Color)
		if derived != tc.derived || zebraOn() != tc.stripe {
			t.Errorf("%s: stripe %#v, want on %v and derived %v", tc.name, zebraBg, tc.stripe, tc.derived)
		}
	}
}

// The derived stripe reaches the panes: on Ocean under 256 colours, row 1 of the sessions table
// is drawn on the derived xterm colour.
func TestApplyBackground_SessionsTableUsesTheDerivedStripe(t *testing.T) {
	withProfile(t, termenv.ANSI256)
	restoreZebra(t)
	orig := lipgloss.HasDarkBackground()
	t.Cleanup(func() { lipgloss.SetHasDarkBackground(orig) })
	if err := ApplyZebra("", ""); err != nil {
		t.Fatal(err)
	}
	ApplyBackground(true, func() termenv.Color { return termenv.RGBColor("#2b66c9") })
	idx, ok := zebraBg.(lipgloss.Color)
	if !ok {
		t.Fatalf("stripe %#v was not derived", zebraBg)
	}
	m := fitModel(t, paneSessions, 100, 24, nil)
	m.rebuildSessionsTable()
	lines, first := tableLines(t, m.sessionsTbl, strings.TrimSpace(m.sessionsTbl.Rows()[0][0]))
	if want := "48;5;" + string(idx); !strings.Contains(lines[first+1], want) {
		t.Errorf("row 1 is not on %s: %q", want, lines[first+1])
	}
}
