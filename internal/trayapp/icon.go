package trayapp

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math"
)

// makeTrayIconPNG draws a crisp 32x32 Retina monochrome template icon (3 interconnected mesh nodes)
// so macOS automatically tints it pure white in Dark Mode and pure black in Light Mode.
func makeTrayIconPNG() []byte {
	const size = 32
	img := image.NewNRGBA(image.Rect(0, 0, size, size))

	// 3 nodes forming a balanced mesh triangle
	nodes := [][2]float64{
		{16, 7.5},
		{8.5, 22.5},
		{23.5, 22.5},
	}

	// Draw anti-aliased connecting edges
	edges := [][2]int{{0, 1}, {1, 2}, {2, 0}}
	for _, e := range edges {
		drawLineAA(img, nodes[e[0]][0], nodes[e[0]][1], nodes[e[1]][0], nodes[e[1]][1], 2.2)
	}

	// Draw solid circular nodes
	for _, n := range nodes {
		drawCircleAA(img, n[0], n[1], 3.8)
	}

	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func drawCircleAA(img *image.NRGBA, cx, cy, r float64) {
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			dx := float64(x) + 0.5 - cx
			dy := float64(y) + 0.5 - cy
			d := math.Hypot(dx, dy)
			alpha := clamp01(r + 0.6 - d)
			if alpha > 0 {
				blendBlack(img, x, y, uint8(alpha*255))
			}
		}
	}
}

func drawLineAA(img *image.NRGBA, x1, y1, x2, y2, thickness float64) {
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
			projX := x1 + t*vx
			projY := y1 + t*vy
			d := math.Hypot(float64(x)+0.5-projX, float64(y)+0.5-projY)
			alpha := clamp01(half + 0.6 - d)
			if alpha > 0 {
				blendBlack(img, x, y, uint8(alpha*255))
			}
		}
	}
}

func blendBlack(img *image.NRGBA, x, y int, a uint8) {
	cur := img.NRGBAAt(x, y)
	if a > cur.A {
		img.SetNRGBA(x, y, color.NRGBA{R: 0, G: 0, B: 0, A: a})
	}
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
