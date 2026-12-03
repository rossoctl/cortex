package tui

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
)

// THE ZEBRA STRIPE: the background of every second table row (tableStyles' Alt). The palette's
// stripe is a faint step off a near-black or near-white terminal background. On a terminal whose
// background is neither, such as macOS Terminal's Ocean profile (mid blue), it was a heavy band
// on every other row (#2203). Two fixes:
//
//   - WHEN THE TERMINAL SAYS WHAT ITS BACKGROUND IS (OSC 11), the stripe is a step off that
//     background (ApplyBackground): darker by the light palette's step, or lighter by the dark
//     palette's step on a background too close to black to go darker. A step in Lab, so it looks
//     as faint on blue as on white, and the text on a dark background keeps its contrast. On
//     black and on white it is the palette's own stripe. Under 256 colours it is the nearest
//     xterm colour, a coarser step (Ocean's #2b66c9 gets #005faf).
//   - IT CAN BE TURNED OFF: AGENTOP_ZEBRA=on|off, which wins; else `zebra: on|off` in agentop's
//     user config; else on.

// ZebraEnv is the variable that turns the stripe on or off.
const ZebraEnv = "AGENTOP_ZEBRA"

// zebraBg is the stripe's background. lipgloss.NoColor is no stripe: the table draws a row on
// Alt only when Alt has a background (table.Model.zebra).
var zebraBg lipgloss.TerminalColor = colorZebraBg

// The palette's steps, in Lab: from black to its dark stripe, and from white to its light stripe.
// A derived stripe takes the same step from the terminal's background, so it is as faint as the
// palette's, and on black or white it is the palette's stripe exactly.
var zebraLighten, zebraDarken = paletteZebraStep(colorZebraBg.Dark, "#000000"), paletteZebraStep(colorZebraBg.Light, "#ffffff")

func paletteZebraStep(stripe, base string) lab {
	s, _ := labOfHex(stripe)
	b, _ := labOfHex(base)
	return lab{s.l - b.l, s.a - b.a, s.b - b.b}
}

func zebraOn() bool {
	_, none := zebraBg.(lipgloss.NoColor)
	return !none
}

// ApplyZebra sets the stripe before the first table is built, from AGENTOP_ZEBRA (env) and the
// user config's zebra (setting). It returns an error naming a value it did not understand,
// which is then ignored. Call it before ApplyBackground, which replaces an on stripe.
func ApplyZebra(env, setting string) error {
	var bad error
	for _, v := range []struct{ name, val string }{{ZebraEnv, env}, {"zebra", setting}} {
		switch strings.ToLower(strings.TrimSpace(v.val)) {
		case "":
			continue
		case "on":
			zebraBg = colorZebraBg
			return bad
		case "off":
			zebraBg = lipgloss.NoColor{}
			return bad
		default:
			if bad == nil {
				bad = fmt.Errorf("%s=%q: want on or off; ignoring it", v.name, v.val)
			}
		}
	}
	zebraBg = colorZebraBg
	return bad
}

// QueryTerminalBackground asks the terminal for its background as lipgloss would: a
// termenv.RGBColor when the terminal answered, termenv's fallback when it did not (COLORFGBG,
// else black), and nil when stdout is not a terminal. Windows terminals are never asked.
func QueryTerminalBackground() termenv.Color {
	return termenv.NewOutput(os.Stdout).BackgroundColor()
}

// ApplyBackground asks the terminal for its background, through query, when something uses the
// answer: the palette when ApplyTheme left the choice to the terminal (pickPalette), and the
// stripe while it is on. Run it before the viewer starts: it is then the only time agentop asks,
// because lipgloss does not ask again once the palette is set, and a question asked from inside
// the viewer races bubbletea for the answer.
//
// The palette is chosen as lipgloss would choose it from the same answer. The stripe is derived
// only from a real answer; termenv's fallback says nothing about the exact colour.
func ApplyBackground(pickPalette bool, query func() termenv.Color) {
	stripe := zebraOn()
	if !pickPalette && !stripe {
		return
	}
	c := query()
	if c == nil {
		return
	}
	if pickPalette {
		_, _, l := termenv.ConvertToRGB(c).Hsl() // termenv's Output.HasDarkBackground
		lipgloss.SetHasDarkBackground(l < 0.5)
	}
	if rgb, ok := c.(termenv.RGBColor); ok && stripe {
		zebraBg = deriveZebra(string(rgb), lipgloss.ColorProfile())
	}
}

// deriveZebra is the stripe for background bg ("#rrggbb") under colour profile p. A profile with
// fewer than 256 colours has no shade near an arbitrary background, so it keeps the palette's.
//
// Under 256 colours the stripe is one of xterm's fixed colours, chosen here rather than by
// termenv: termenv rounds by a distance that can land on a heavy grey (#33333a goes to #5f5f5f,
// though #303030 is nearer). It is the one nearest the derived colour among those on the
// stripe's side of bg by at least half a step, so it is never invisible. That can be a
// larger step than intended (Ocean's blue gets #005faf), and on a background the cube has no
// dark shade of, a grey (Solarized Dark's #002b36 gets #1c1c1c).
func deriveZebra(bg string, p termenv.Profile) lipgloss.TerminalColor {
	if p != termenv.TrueColor && p != termenv.ANSI256 {
		return colorZebraBg
	}
	b, ok := labOfHex(bg)
	if !ok {
		return colorZebraBg
	}
	step := zebraDarken
	darker := b.l >= -1.5*zebraDarken.l // room below bg for a darker step
	if !darker {
		step = zebraLighten
	}
	t := lab{b.l + step.l, b.a + step.a, b.b + step.b}
	if p == termenv.TrueColor {
		return lipgloss.Color(t.hex())
	}
	best, bestD := -1, 0.0
	for i := 16; i < 256; i++ {
		c := labOf(xterm256(i))
		if (darker && c.l > b.l+step.l/2) || (!darker && c.l < b.l+step.l/2) {
			continue
		}
		if d := deltaE(c, t); best < 0 || d < bestD {
			best, bestD = i, d
		}
	}
	if best < 0 {
		return colorZebraBg
	}
	return lipgloss.Color(strconv.Itoa(best))
}
