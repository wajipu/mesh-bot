package trayapp

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math"
)

// MascotMood selects which playful yellow smiley expression is shown in the macOS menu bar.
type MascotMood int

const (
	MoodHappy MascotMood = iota
	MoodThinking
	MoodShocked
	MoodSleepy
)

var (
	smileyCache = map[MascotMood][]byte{}
)

// makeSmileyIconPNG returns a crisp 32x32 Retina yellow smiley mascot PNG for the given mood.
func makeSmileyIconPNG(mood MascotMood) []byte {
	if cached, ok := smileyCache[mood]; ok {
		return cached
	}

	const size = 32
	img := image.NewNRGBA(image.Rect(0, 0, size, size))

	cx, cy, radius := 16.0, 16.0, 13.5

	// 1. Sunny yellow face with subtle top-left highlight & warm amber rim
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			dx := float64(x) + 0.5 - cx
			dy := float64(y) + 0.5 - cy
			d := math.Hypot(dx, dy)
			if d > radius+0.8 {
				continue
			}
			alpha := clamp01(radius + 0.6 - d)
			// Subtle warm gradient from bright lemon top-left to rich gold bottom-right
			grad := clamp01((dx+dy)/(2*radius)*0.5 + 0.5)
			r := lerpU8(255, 250, grad)
			g := lerpU8(232, 192, grad)
			b := lerpU8(78, 28, grad)
			if d > radius-1.3 {
				// Crisp golden-brown outline
				r, g, b = 204, 132, 12
			}
			blendRGBA(img, x, y, color.NRGBA{R: r, G: g, B: b, A: uint8(alpha * 255)})
		}
	}

	ink := color.NRGBA{R: 54, G: 38, B: 18, A: 255}
	blush := color.NRGBA{R: 255, G: 118, B: 118, A: 120}

	switch mood {
	case MoodHappy:
		// Rosy cheeks
		drawFilledCircle(img, 9.2, 18.8, 2.5, blush)
		drawFilledCircle(img, 22.8, 18.8, 2.5, blush)
		// Bright eyes
		drawFilledCircle(img, 11.5, 13.2, 1.85, ink)
		drawFilledCircle(img, 20.5, 13.2, 1.85, ink)
		// Tiny eye sparkle
		drawFilledCircle(img, 11.0, 12.6, 0.65, color.NRGBA{255, 255, 255, 230})
		drawFilledCircle(img, 20.0, 12.6, 0.65, color.NRGBA{255, 255, 255, 230})
		// Big cheerful smile arc
		drawArc(img, 16.0, 16.2, 6.2, 0.22*math.Pi, 0.78*math.Pi, 1.9, ink)

	case MoodThinking:
		// Focused eyebrows
		drawSegment(img, 9.0, 10.2, 13.6, 10.8, 1.5, ink)
		drawSegment(img, 18.4, 10.6, 23.0, 9.6, 1.5, ink)
		// Side-glancing eyes
		drawFilledCircle(img, 12.2, 13.8, 1.75, ink)
		drawFilledCircle(img, 21.2, 13.8, 1.75, ink)
		// Thinking flat/slight-curve mouth
		drawSegment(img, 12.2, 21.0, 19.8, 20.2, 1.8, ink)

	case MoodShocked:
		// Wide alarmed eyes (white sclera + dark pupils)
		white := color.NRGBA{255, 255, 255, 245}
		drawFilledCircle(img, 11.2, 13.2, 2.8, white)
		drawFilledCircle(img, 20.8, 13.2, 2.8, white)
		drawFilledCircle(img, 11.2, 13.4, 1.35, ink)
		drawFilledCircle(img, 20.8, 13.4, 1.35, ink)
		// Open "O" mouth
		drawFilledCircle(img, 16.0, 21.6, 3.0, ink)
		drawFilledCircle(img, 16.0, 22.4, 1.5, color.NRGBA{235, 92, 92, 255})
		// Sweat drop on forehead
		sweat := color.NRGBA{R: 56, G: 182, B: 255, A: 255}
		drawFilledCircle(img, 24.5, 9.8, 2.2, sweat)
		drawSegment(img, 24.5, 6.4, 24.5, 9.5, 1.8, sweat)

	case MoodSleepy:
		// Closed sleeping eyes (curved arcs)
		drawArc(img, 11.3, 13.2, 2.6, 0.15*math.Pi, 0.85*math.Pi, 1.7, ink)
		drawArc(img, 20.7, 13.2, 2.6, 0.15*math.Pi, 0.85*math.Pi, 1.7, ink)
		// Soft blush
		drawFilledCircle(img, 9.2, 18.2, 2.1, blush)
		drawFilledCircle(img, 22.8, 18.2, 2.1, blush)
		// Small peaceful mouth
		drawFilledCircle(img, 16.0, 21.0, 1.6, ink)
	}

	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	out := buf.Bytes()
	smileyCache[mood] = out
	return out
}

func drawFilledCircle(img *image.NRGBA, cx, cy, r float64, c color.NRGBA) {
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			d := math.Hypot(float64(x)+0.5-cx, float64(y)+0.5-cy)
			a := clamp01(r + 0.6 - d)
			if a > 0 {
				col := c
				col.A = uint8(float64(c.A) * a)
				blendRGBA(img, x, y, col)
			}
		}
	}
}

func drawSegment(img *image.NRGBA, x1, y1, x2, y2, thickness float64, c color.NRGBA) {
	b := img.Bounds()
	half := thickness / 2.0
	vx, vy := x2-x1, y2-y1
	segLenSq := vx*vx + vy*vy
	if segLenSq == 0 {
		return
	}
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			px := float64(x) + 0.5 - x1
			py := float64(y) + 0.5 - y1
			t := clamp01((px*vx + py*vy) / segLenSq)
			d := math.Hypot(float64(x)+0.5-(x1+t*vx), float64(y)+0.5-(y1+t*vy))
			a := clamp01(half + 0.55 - d)
			if a > 0 {
				col := c
				col.A = uint8(float64(c.A) * a)
				blendRGBA(img, x, y, col)
			}
		}
	}
}

func drawArc(img *image.NRGBA, cx, cy, r, startRad, endRad, thickness float64, c color.NRGBA) {
	steps := 28
	prevX := cx + r*math.Cos(startRad)
	prevY := cy + r*math.Sin(startRad)
	for i := 1; i <= steps; i++ {
		ang := startRad + (endRad-startRad)*float64(i)/float64(steps)
		nx := cx + r*math.Cos(ang)
		ny := cy + r*math.Sin(ang)
		drawSegment(img, prevX, prevY, nx, ny, thickness, c)
		prevX, prevY = nx, ny
	}
}

func blendRGBA(img *image.NRGBA, x, y int, src color.NRGBA) {
	if src.A == 0 {
		return
	}
	dst := img.NRGBAAt(x, y)
	sa := float64(src.A) / 255.0
	da := float64(dst.A) / 255.0
	outA := sa + da*(1-sa)
	if outA <= 0 {
		return
	}
	outR := (float64(src.R)*sa + float64(dst.R)*da*(1-sa)) / outA
	outG := (float64(src.G)*sa + float64(dst.G)*da*(1-sa)) / outA
	outB := (float64(src.B)*sa + float64(dst.B)*da*(1-sa)) / outA
	img.SetNRGBA(x, y, color.NRGBA{
		R: uint8(math.Round(outR)),
		G: uint8(math.Round(outG)),
		B: uint8(math.Round(outB)),
		A: uint8(math.Round(outA * 255)),
	})
}

func lerpU8(a, b uint8, t float64) uint8 {
	return uint8(math.Round(float64(a)*(1-t) + float64(b)*t))
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
