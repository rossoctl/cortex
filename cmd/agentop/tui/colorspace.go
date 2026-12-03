package tui

import (
	"fmt"
	"math"
)

// lab is a CIELAB colour under a D65 white. l is perceived lightness, 0 (black) to 100 (white),
// so a step in l looks the same size on any background, which a step in RGB does not.
type lab struct{ l, a, b float64 }

// labOfHex reads "#rrggbb", the form termenv gives a terminal's answer in.
func labOfHex(h string) (lab, bool) {
	var r, g, b uint8
	if len(h) != 7 || h[0] != '#' {
		return lab{}, false
	}
	if _, err := fmt.Sscanf(h, "#%02x%02x%02x", &r, &g, &b); err != nil {
		return lab{}, false
	}
	return labOf(r, g, b), true
}

const (
	labEps   = 216.0 / 24389
	labKappa = 24389.0 / 27
	whiteX   = 0.95047 // D65
	whiteZ   = 1.08883
)

func labOf(r8, g8, b8 uint8) lab {
	r, g, b := srgbToLinear(r8), srgbToLinear(g8), srgbToLinear(b8)
	fx := labF((0.4124*r + 0.3576*g + 0.1805*b) / whiteX)
	fy := labF(0.2126*r + 0.7152*g + 0.0722*b)
	fz := labF((0.0193*r + 0.1192*g + 0.9505*b) / whiteZ)
	return lab{116*fy - 16, 500 * (fx - fy), 200 * (fy - fz)}
}

// hex is c as "#rrggbb", each channel clamped into sRGB.
func (c lab) hex() string {
	fy := (c.l + 16) / 116
	x, y, z := labFInv(fy+c.a/500)*whiteX, labFInv(fy), labFInv(fy-c.b/200)*whiteZ
	return fmt.Sprintf("#%02x%02x%02x",
		linearToSRGB(3.2406*x-1.5372*y-0.4986*z),
		linearToSRGB(-0.9689*x+1.8758*y+0.0415*z),
		linearToSRGB(0.0557*x-0.2040*y+1.0570*z))
}

// deltaE is the CIE76 distance: about 2.3 is the smallest difference most people see.
func deltaE(p, q lab) float64 { return math.Hypot(math.Hypot(p.l-q.l, p.a-q.a), p.b-q.b) }

func srgbToLinear(c uint8) float64 {
	v := float64(c) / 255
	if v <= 0.04045 {
		return v / 12.92
	}
	return math.Pow((v+0.055)/1.055, 2.4)
}

func linearToSRGB(v float64) uint8 {
	if v <= 0.0031308 {
		v *= 12.92
	} else {
		v = 1.055*math.Pow(v, 1/2.4) - 0.055
	}
	return uint8(math.Round(math.Max(0, math.Min(1, v)) * 255))
}

func labF(t float64) float64 {
	if t > labEps {
		return math.Cbrt(t)
	}
	return (labKappa*t + 16) / 116
}

func labFInv(t float64) float64 {
	if t3 := t * t * t; t3 > labEps {
		return t3
	}
	return (116*t - 16) / labKappa
}

// xterm256 is the colour xterm gives palette index i, 16 to 255: the 6×6×6 cube, then the
// grey ramp. Indexes 0 to 15 are left out because each terminal theme sets its own.
func xterm256(i int) (r, g, b uint8) {
	if i >= 232 {
		v := uint8(8 + 10*(i-232))
		return v, v, v
	}
	lv := [6]uint8{0, 95, 135, 175, 215, 255}
	i -= 16
	return lv[i/36], lv[i/6%6], lv[i%6]
}
