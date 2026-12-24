//go:build ignore

package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"

	xdraw "golang.org/x/image/draw"
)

func main() {
	const masterSize = 512
	master := renderLogo(masterSize)

	if err := os.MkdirAll("assets", 0o755); err != nil {
		panic(err)
	}

	// Save 256x256 PNG for MyGo window SetIcon & web UI.
	png256 := resize(master, 256)
	var buf256 bytes.Buffer
	if err := png.Encode(&buf256, png256); err != nil {
		panic(err)
	}
	if err := os.WriteFile(filepath.Join("assets", "icon.png"), buf256.Bytes(), 0o644); err != nil {
		panic(err)
	}
	if err := os.WriteFile(filepath.Join("web", "icon.png"), buf256.Bytes(), 0o644); err != nil {
		panic(err)
	}

	// Build multi-resolution Windows .ico (modern PNG-compressed entries supported on Vista/Win7/10/11).
	sizes := []int{16, 24, 32, 48, 64, 128, 256}
	var entries [][]byte
	for _, sz := range sizes {
		img := resize(master, sz)
		var b bytes.Buffer
		if err := png.Encode(&b, img); err != nil {
			panic(err)
		}
		entries = append(entries, b.Bytes())
	}

	icoBytes := buildICO(sizes, entries)
	if err := os.WriteFile(filepath.Join("assets", "icon.ico"), icoBytes, 0o644); err != nil {
		panic(err)
	}
	fmt.Printf("Generated assets/icon.png (%d bytes), web/icon.png, and assets/icon.ico (%d bytes, %d sizes)\n",
		buf256.Len(), len(icoBytes), len(sizes))
}

func resize(src image.Image, size int) *image.NRGBA {
	dst := image.NewNRGBA(image.Rect(0, 0, size, size))
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), xdraw.Over, nil)
	return dst
}

// renderLogo draws an anti-aliased Colab Studio squircle emblem:
// - Deep midnight-slate squircle with subtle metallic rim
// - Iconic Colab amber-to-orange interlocking dual rings / infinity compute emblem
// - Electric blue GPU spark accent in the center
func renderLogo(size int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	s := float64(size)
	cx, cy := s/2, s/2

	// Supersample 3x3 per pixel for razor-sharp anti-aliasing.
	const aa = 3
	const invAA = 1.0 / float64(aa)
	const samples = float64(aa * aa)

	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			var rSum, gSum, bSum, aSum float64
			for sy := 0; sy < aa; sy++ {
				for sx := 0; sx < aa; sx++ {
					px := float64(x) + (float64(sx)+0.5)*invAA
					py := float64(y) + (float64(sy)+0.5)*invAA
					r, g, b, a := sampleLogo(px, py, cx, cy, s)
					rSum += r * a
					gSum += g * a
					bSum += b * a
					aSum += a
				}
			}
			aAvg := aSum / samples
			if aAvg <= 0.001 {
				continue
			}
			rOut := clampByte((rSum / aSum) * 255)
			gOut := clampByte((gSum / aSum) * 255)
			bOut := clampByte((bSum / aSum) * 255)
			aOut := clampByte(aAvg * 255)
			img.SetNRGBA(x, y, color.NRGBA{R: rOut, G: gOut, B: bOut, A: aOut})
		}
	}
	return img
}

func sampleLogo(px, py, cx, cy, s float64) (r, g, b, a float64) {
	// Normalized coordinates in [-1, 1]
	nx := (px - cx) / (s * 0.5)
	ny := (py - cy) / (s * 0.5)

	// Rounded-square SDF (squircle container)
	dBox := sdRoundedBox(nx, ny, 0.88, 0.88, 0.24)
	if dBox > 0 {
		return 0, 0, 0, 0
	}

	// Base dark navy-indigo gradient background
	tGrad := clamp01((nx + ny + 1.6) / 3.2)
	bgR := lerp(0.08, 0.04, tGrad)
	bgG := lerp(0.12, 0.07, tGrad)
	bgB := lerp(0.22, 0.14, tGrad)

	// Subtle top-left radial glow
	glowDist := math.Hypot(nx+0.35, ny+0.42)
	glow := math.Exp(-glowDist * glowDist * 2.2)
	bgR += 0.14 * glow
	bgG += 0.08 * glow
	bgB += 0.03 * glow

	// Metallic border ring inside squircle edge
	if dBox > -0.032 {
		rimT := clamp01((ny + 1.0) * 0.5)
		bgR = lerp(0.98, 0.25, rimT)
		bgG = lerp(0.66, 0.36, rimT)
		bgB = lerp(0.18, 0.56, rimT)
	}

	cr, cg, cb := bgR, bgG, bgB

	// Colab-inspired interlocking dual rings (CO) with smooth rounded endcaps
	// Left C-ring centered at (-0.23, 0), Right C-ring centered at (+0.23, 0)
	const centerOff = 0.23
	const ringR = 0.30
	const halfThick = 0.088

	inLeftC := sdArcCapped(nx+centerOff, ny, ringR, halfThick, 0.58, 2*math.Pi-0.58) <= 0
	inRightC := sdArcCapped(nx-centerOff, ny, ringR, halfThick, math.Pi+0.58, 3*math.Pi-0.58) <= 0

	// Layer order: upper half of right ring passes OVER left ring, lower half passes UNDER (true weave!)
	drawLeft := func() {
		gT := clamp01((ny + 0.42) / 0.84)
		cr = lerp(1.00, 0.96, gT)
		cg = lerp(0.78, 0.50, gT)
		cb = lerp(0.18, 0.06, gT)
	}
	drawRight := func() {
		gT := clamp01((nx - ny + 0.5) / 1.2)
		cr = lerp(0.99, 0.90, gT)
		cg = lerp(0.56, 0.30, gT)
		cb = lerp(0.08, 0.04, gT)
	}

	if inLeftC && inRightC {
		if ny < 0 {
			drawRight()
		} else {
			drawLeft()
		}
	} else if inLeftC {
		drawLeft()
	} else if inRightC {
		drawRight()
	}

	// Crisp cyan-blue GPU status orb centered inside right ring
	dotDist := math.Hypot(nx-centerOff, ny)
	if dotDist <= 0.11 {
		dt := clamp01(dotDist / 0.11)
		cr = lerp(0.55, 0.16, dt)
		cg = lerp(0.90, 0.54, dt)
		cb = lerp(1.00, 0.98, dt)
	}

	// Subtle GPU chip pins on top and bottom
	for _, pxPin := range []float64{-0.22, 0.0, 0.22} {
		if sdSegment(nx, ny, pxPin, -0.58, pxPin, -0.68) <= 0.026 ||
			sdSegment(nx, ny, pxPin, 0.58, pxPin, 0.68) <= 0.026 {
			cr, cg, cb = 0.38, 0.66, 0.98
		}
	}

	return clamp01(cr), clamp01(cg), clamp01(cb), 1.0
}

// sdArcCapped returns signed distance to a circular arc of radius r and half-thickness thick
// spanning [startAng, endAng] (radians, startAng < endAng) with smooth circular endcaps.
func sdArcCapped(x, y, r, thick, startAng, endAng float64) float64 {
	ang := math.Atan2(y, x)
	if ang < 0 {
		ang += 2 * math.Pi
	}
	// Check if angle (or angle + 2*pi) lies inside [startAng, endAng].
	inSpan := (ang >= startAng && ang <= endAng) || (ang+2*math.Pi >= startAng && ang+2*math.Pi <= endAng)
	if inSpan {
		return math.Abs(math.Hypot(x, y)-r) - thick
	}
	d1 := math.Hypot(x-r*math.Cos(startAng), y-r*math.Sin(startAng)) - thick
	d2 := math.Hypot(x-r*math.Cos(endAng), y-r*math.Sin(endAng)) - thick
	return math.Min(d1, d2)
}

func sdRoundedBox(x, y, bx, by, r float64) float64 {
	qx := math.Abs(x) - bx + r
	qy := math.Abs(y) - by + r
	return math.Hypot(math.Max(qx, 0), math.Max(qy, 0)) + math.Min(math.Max(qx, qy), 0) - r
}

func sdSegment(px, py, ax, ay, bx, by float64) float64 {
	pax, pay := px-ax, py-ay
	bax, bay := bx-ax, by-ay
	h := clamp01((pax*bax + pay*bay) / (bax*bax + bay*bay))
	return math.Hypot(pax-bax*h, pay-bay*h)
}

func lerp(a, b, t float64) float64 { return a + (b-a)*t }
func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
func clampByte(v float64) uint8 {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return uint8(math.Round(v))
}

func buildICO(sizes []int, pngs [][]byte) []byte {
	var out bytes.Buffer
	// ICONDIR header (6 bytes)
	_ = binary.Write(&out, binary.LittleEndian, uint16(0))            // reserved
	_ = binary.Write(&out, binary.LittleEndian, uint16(1))            // type = ICO
	_ = binary.Write(&out, binary.LittleEndian, uint16(len(sizes)))   // count

	offset := uint32(6 + 16*len(sizes))
	for i, sz := range sizes {
		w := uint8(sz)
		h := uint8(sz)
		if sz >= 256 {
			w = 0
			h = 0
		}
		out.WriteByte(w)
		out.WriteByte(h)
		out.WriteByte(0) // color count
		out.WriteByte(0) // reserved
		_ = binary.Write(&out, binary.LittleEndian, uint16(1))                 // planes
		_ = binary.Write(&out, binary.LittleEndian, uint16(32))                // bpp
		_ = binary.Write(&out, binary.LittleEndian, uint32(len(pngs[i])))      // size
		_ = binary.Write(&out, binary.LittleEndian, offset)                    // offset
		offset += uint32(len(pngs[i]))
	}
	for _, p := range pngs {
		out.Write(p)
	}
	return out.Bytes()
}
