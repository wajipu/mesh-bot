package trayapp

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math"
	"sync"
)

// MascotMood selects which playful yellow smiley animation is shown in the macOS menu bar.
type MascotMood int

const (
	MoodHappy MascotMood = iota
	MoodThinking
	MoodShocked
	MoodSleepy
)

type frameKey struct {
	mood  MascotMood
	frame int
}

var (
	frameCacheMu sync.Mutex
	frameCache   = map[frameKey][]byte{}
)

// moodFrameCount returns how many animation frames a mood loops over.
func moodFrameCount(mood MascotMood) int {
	switch mood {
	case MoodHappy:
		// 12 frames (~3.6s open eyes, 1 frame blink)
		return 13
	case MoodThinking:
		return 4
	case MoodShocked:
		return 4
	case MoodSleepy:
		return 4
	default:
		return 1
	}
}

// makeSmileyFramePNG returns a cached 32x32 Retina animated frame PNG for (mood, frame).
func makeSmileyFramePNG(mood MascotMood, frame int) []byte {
	n := moodFrameCount(mood)
	if n <= 0 {
		n = 1
	}
	f := frame % n
	// For MoodHappy, frames 0..11 are identical open-eye frame 0; frame 12 is the blink frame.
	if mood == MoodHappy && f < 12 {
		f = 0
	}

	key := frameKey{mood: mood, frame: f}
	frameCacheMu.Lock()
	if cached, ok := frameCache[key]; ok {
		frameCacheMu.Unlock()
		return cached
	}
	frameCacheMu.Unlock()

	pngBytes := renderSmileyFrame(mood, f)

	frameCacheMu.Lock()
	frameCache[key] = pngBytes
	frameCacheMu.Unlock()
	return pngBytes
}

func renderSmileyFrame(mood MascotMood, f int) []byte {
	const size = 32
	img := image.NewNRGBA(image.Rect(0, 0, size, size))

	// Subtle per-frame bob / wiggle offsets
	ox, oy := 0.0, 0.0
	switch mood {
	case MoodThinking:
		bobs := []float64{0, -1.0, 0, 0.6}
		oy = bobs[f%4]
	case MoodShocked:
		shakes := []float64{-1.1, 1.1, -0.7, 0.7}
		ox = shakes[f%4]
	case MoodSleepy:
		breaths := []float64{0, 0.5, 0.8, 0.5}
		oy = breaths[f%4]
	}

	cx, cy, radius := 16.0+ox, 16.0+oy, 13.0

	// 1. Sunny yellow face with warm highlight & crisp amber outline
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			dx := float64(x) + 0.5 - cx
			dy := float64(y) + 0.5 - cy
			d := math.Hypot(dx, dy)
			if d > radius+0.8 {
				continue
			}
			alpha := clamp01(radius + 0.6 - d)
			grad := clamp01((dx+dy)/(2*radius)*0.5 + 0.5)
			r := lerpU8(255, 250, grad)
			g := lerpU8(232, 192, grad)
			b := lerpU8(78, 28, grad)
			if d > radius-1.3 {
				r, g, b = 204, 132, 12
			}
			blendRGBA(img, x, y, color.NRGBA{R: r, G: g, B: b, A: uint8(alpha * 255)})
		}
	}

	ink := color.NRGBA{R: 54, G: 38, B: 18, A: 255}
	blush := color.NRGBA{R: 255, G: 118, B: 118, A: 120}

	switch mood {
	case MoodHappy:
		drawFilledCircle(img, cx-6.6, cy+2.7, 2.4, blush)
		drawFilledCircle(img, cx+6.6, cy+2.7, 2.4, blush)
		if f == 12 {
			// Cute blink!
			drawArc(img, cx-4.4, cy-2.3, 2.3, 1.15*math.Pi, 1.85*math.Pi, 1.7, ink)
			drawArc(img, cx+4.4, cy-2.3, 2.3, 1.15*math.Pi, 1.85*math.Pi, 1.7, ink)
		} else {
			drawFilledCircle(img, cx-4.4, cy-2.7, 1.8, ink)
			drawFilledCircle(img, cx+4.4, cy-2.7, 1.8, ink)
			drawFilledCircle(img, cx-4.9, cy-3.3, 0.65, color.NRGBA{255, 255, 255, 235})
			drawFilledCircle(img, cx+3.9, cy-3.3, 0.65, color.NRGBA{255, 255, 255, 235})
		}
		drawArc(img, cx, cy+0.3, 6.0, 0.22*math.Pi, 0.78*math.Pi, 1.9, ink)

	case MoodThinking:
		// Eyes scan left -> center -> right -> center
		eyeShift := []float64{-1.2, 0.0, 1.2, 0.0}[f%4]
		drawSegment(img, cx-6.8, cy-5.6, cx-2.4, cy-5.0, 1.5, ink)
		drawSegment(img, cx+2.4, cy-5.2, cx+6.8, cy-6.2, 1.5, ink)
		drawFilledCircle(img, cx-4.4+eyeShift, cy-2.1, 1.75, ink)
		drawFilledCircle(img, cx+4.4+eyeShift, cy-2.1, 1.75, ink)
		drawSegment(img, cx-3.6, cy+4.8, cx+3.6, cy+4.0, 1.8, ink)

	case MoodShocked:
		white := color.NRGBA{255, 255, 255, 245}
		drawFilledCircle(img, cx-4.6, cy-2.6, 2.7, white)
		drawFilledCircle(img, cx+4.6, cy-2.6, 2.7, white)
		drawFilledCircle(img, cx-4.6, cy-2.4, 1.3, ink)
		drawFilledCircle(img, cx+4.6, cy-2.4, 1.3, ink)
		// Animated O-mouth pulsing
		mouthR := []float64{2.7, 3.1, 2.9, 2.5}[f%4]
		drawFilledCircle(img, cx, cy+5.4, mouthR, ink)
		drawFilledCircle(img, cx, cy+6.1, mouthR*0.48, color.NRGBA{235, 92, 92, 255})
		// Sliding sweat drop
		sweatY := cy - 7.5 + float64(f%4)*1.4
		sweat := color.NRGBA{R: 56, G: 182, B: 255, A: 255}
		drawFilledCircle(img, cx+8.6, sweatY+2.0, 2.0, sweat)
		drawSegment(img, cx+8.6, sweatY-1.0, cx+8.6, sweatY+1.8, 1.6, sweat)

	case MoodSleepy:
		drawArc(img, cx-4.5, cy-2.6, 2.5, 0.15*math.Pi, 0.85*math.Pi, 1.7, ink)
		drawArc(img, cx+4.5, cy-2.6, 2.5, 0.15*math.Pi, 0.85*math.Pi, 1.7, ink)
		drawFilledCircle(img, cx-6.5, cy+2.1, 2.0, blush)
		drawFilledCircle(img, cx+6.5, cy+2.1, 2.0, blush)
		// Breathing sleep bubble expanding & shrinking
		bubbleR := []float64{1.4, 2.1, 2.6, 1.9}[f%4]
		drawFilledCircle(img, cx+1.6, cy+5.0, 1.3, ink)
		drawFilledCircle(img, cx+4.2, cy+4.8, bubbleR, color.NRGBA{155, 220, 255, 210})
		drawFilledCircle(img, cx+3.6, cy+4.2, bubbleR*0.35, color.NRGBA{255, 255, 255, 220})
	}

	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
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
