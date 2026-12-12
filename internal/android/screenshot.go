package android

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"math"
)

// ProcessScreenshot decodes PNG bytes from `adb exec-out screencap -p`, optionally downscales to maxDim,
// optionally draws Set-of-Marks ref boxes/labels onto the image, detects suspected FLAG_SECURE all-black frames,
// and returns base64-encoded JPEG data plus metadata.
func ProcessScreenshot(pngBytes []byte, maxDim int, elements []Element, annotate bool) (b64 string, meta map[string]any, err error) {
	if len(pngBytes) == 0 {
		return "", nil, fmt.Errorf("empty screencap output")
	}
	// Strip leading non-PNG preamble if adb printed any warning before the PNG magic header.
	pngSig := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}
	if idx := bytes.Index(pngBytes, pngSig); idx > 0 {
		pngBytes = pngBytes[idx:]
	}
	src, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		return "", nil, fmt.Errorf("decode screencap png: %w", err)
	}
	srcBounds := src.Bounds()
	origW, origH := srcBounds.Dx(), srcBounds.Dy()
	if origW <= 0 || origH <= 0 {
		return "", nil, fmt.Errorf("invalid screenshot dimensions %dx%d", origW, origH)
	}

	if maxDim <= 0 {
		maxDim = 1280
	}
	scale := 1.0
	maxEdge := origW
	if origH > maxEdge {
		maxEdge = origH
	}
	if maxEdge > maxDim {
		scale = float64(maxDim) / float64(maxEdge)
	}

	dstW := int(math.Round(float64(origW) * scale))
	dstH := int(math.Round(float64(origH) * scale))
	if dstW < 1 {
		dstW = 1
	}
	if dstH < 1 {
		dstH = 1
	}

	dst := resizeImageRGBA(src, dstW, dstH)
	flagSecure := isAllBlack(dst)

	annotatedCount := 0
	if annotate && len(elements) > 0 {
		annotatedCount = drawAnnotations(dst, elements, scale)
	}

	var outBuf bytes.Buffer
	if err := jpeg.Encode(&outBuf, dst, &jpeg.Options{Quality: 75}); err != nil {
		return "", nil, fmt.Errorf("encode screenshot jpeg: %w", err)
	}

	meta = map[string]any{
		"width":           dstW,
		"height":          dstH,
		"original_width":  origW,
		"original_height": origH,
		"scale":           math.Round(scale*1000) / 1000,
	}
	if annotate {
		meta["annotated"] = true
		meta["annotated_count"] = annotatedCount
	}
	if flagSecure {
		meta["flag_secure_suspected"] = true
	}
	return base64.StdEncoding.EncodeToString(outBuf.Bytes()), meta, nil
}

func resizeImageRGBA(src image.Image, dstW, dstH int) *image.RGBA {
	sb := src.Bounds()
	srcW, srcH := sb.Dx(), sb.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	if srcW <= 0 || srcH <= 0 || dstW <= 0 || dstH <= 0 {
		return dst
	}
	if srcW == dstW && srcH == dstH {
		draw.Draw(dst, dst.Bounds(), src, sb.Min, draw.Src)
		return dst
	}

	switch s := src.(type) {
	case *image.RGBA:
		xOff := make([]int, dstW)
		for x := range dstW {
			sx := sb.Min.X + (x*srcW)/dstW
			xOff[x] = (sx - sb.Min.X) * 4
		}
		for y := range dstH {
			sy := sb.Min.Y + (y*srcH)/dstH
			syOff := (sy - sb.Min.Y) * s.Stride
			srcRow := s.Pix[syOff : syOff+srcW*4]
			dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+dstW*4]
			for x, sxOff := range xOff {
				di := x * 4
				sp := srcRow[sxOff : sxOff+4 : sxOff+4]
				dp := dstRow[di : di+4 : di+4]
				dp[0] = sp[0]
				dp[1] = sp[1]
				dp[2] = sp[2]
				dp[3] = sp[3]
			}
		}
		return dst

	case *image.NRGBA:
		xOff := make([]int, dstW)
		for x := range dstW {
			sx := sb.Min.X + (x*srcW)/dstW
			xOff[x] = (sx - sb.Min.X) * 4
		}
		for y := range dstH {
			sy := sb.Min.Y + (y*srcH)/dstH
			syOff := (sy - sb.Min.Y) * s.Stride
			srcRow := s.Pix[syOff : syOff+srcW*4]
			dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+dstW*4]
			for x, sxOff := range xOff {
				di := x * 4
				sp := srcRow[sxOff : sxOff+4 : sxOff+4]
				dp := dstRow[di : di+4 : di+4]
				a := sp[3]
				switch a {
				case 0xff:
					dp[0] = sp[0]
					dp[1] = sp[1]
					dp[2] = sp[2]
					dp[3] = 0xff
				case 0:
					dp[0] = 0
					dp[1] = 0
					dp[2] = 0
					dp[3] = 0
				default:
					a32 := uint32(a)
					r := uint32(sp[0])
					g := uint32(sp[1])
					b := uint32(sp[2])
					dp[0] = uint8(((r | r<<8) * a32 / 0xff) >> 8)
					dp[1] = uint8(((g | g<<8) * a32 / 0xff) >> 8)
					dp[2] = uint8(((b | b<<8) * a32 / 0xff) >> 8)
					dp[3] = a
				}
			}
		}
		return dst

	default:
		for y := range dstH {
			sy := sb.Min.Y + (y*srcH)/dstH
			for x := range dstW {
				sx := sb.Min.X + (x*srcW)/dstW
				dst.Set(x, y, src.At(sx, sy))
			}
		}
		return dst
	}
}

// isAllBlack samples a grid of pixels to detect blank FLAG_SECURE screenshots quickly.
func isAllBlack(img *image.RGBA) bool {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	stepX := w / 16
	if stepX < 1 {
		stepX = 1
	}
	stepY := h / 16
	if stepY < 1 {
		stepY = 1
	}
	for y := 0; y < h; y += stepY {
		for x := 0; x < w; x += stepX {
			c := img.RGBAAt(x, y)
			if c.R > 4 || c.G > 4 || c.B > 4 {
				return false
			}
		}
	}
	return true
}

func drawAnnotations(img *image.RGBA, elements []Element, scale float64) int {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	boxColor := color.RGBA{R: 235, G: 52, B: 52, A: 255}
	bgColor := color.RGBA{R: 220, G: 38, B: 38, A: 255}
	fgColor := color.RGBA{R: 255, G: 255, B: 255, A: 255}

	count := 0
	for _, el := range elements {
		if !el.Interactive() && el.DisplayLabel() == "" {
			continue
		}
		x1 := int(math.Round(float64(el.Bounds.X) * scale))
		y1 := int(math.Round(float64(el.Bounds.Y) * scale))
		x2 := int(math.Round(float64(el.Bounds.X+el.Bounds.Width) * scale))
		y2 := int(math.Round(float64(el.Bounds.Y+el.Bounds.Height) * scale))
		if x1 < 0 {
			x1 = 0
		}
		if y1 < 0 {
			y1 = 0
		}
		if x2 >= w {
			x2 = w - 1
		}
		if y2 >= h {
			y2 = h - 1
		}
		if x2-x1 < 4 || y2-y1 < 4 {
			continue
		}
		drawRectOutline(img, x1, y1, x2, y2, 2, boxColor)
		drawBadge(img, x1, y1, el.Ref, bgColor, fgColor)
		count++
	}
	return count
}

func drawRectOutline(img *image.RGBA, x1, y1, x2, y2, thickness int, c color.RGBA) {
	b := img.Bounds()
	for t := 0; t < thickness; t++ {
		for x := x1; x <= x2; x++ {
			if y1+t >= b.Min.Y && y1+t < b.Max.Y && x >= b.Min.X && x < b.Max.X {
				img.SetRGBA(x, y1+t, c)
			}
			if y2-t >= b.Min.Y && y2-t < b.Max.Y && x >= b.Min.X && x < b.Max.X {
				img.SetRGBA(x, y2-t, c)
			}
		}
		for y := y1; y <= y2; y++ {
			if x1+t >= b.Min.X && x1+t < b.Max.X && y >= b.Min.Y && y < b.Max.Y {
				img.SetRGBA(x1+t, y, c)
			}
			if x2-t >= b.Min.X && x2-t < b.Max.X && y >= b.Min.Y && y < b.Max.Y {
				img.SetRGBA(x2-t, y, c)
			}
		}
	}
}

// Tiny 4x6 bitmap font for Set-of-Marks ref labels ("a1", "a24", ...).
var tinyGlyphs = map[rune][6]uint8{
	'a': {0b0000, 0b0110, 0b0001, 0b0111, 0b1001, 0b0111},
	'0': {0b0110, 0b1001, 0b1011, 0b1101, 0b1001, 0b0110},
	'1': {0b0010, 0b0110, 0b0010, 0b0010, 0b0010, 0b0111},
	'2': {0b0110, 0b1001, 0b0010, 0b0100, 0b1000, 0b1111},
	'3': {0b1110, 0b0001, 0b0110, 0b0001, 0b0001, 0b1110},
	'4': {0b1001, 0b1001, 0b1111, 0b0001, 0b0001, 0b0001},
	'5': {0b1111, 0b1000, 0b1110, 0b0001, 0b0001, 0b1110},
	'6': {0b0110, 0b1000, 0b1110, 0b1001, 0b1001, 0b0110},
	'7': {0b1111, 0b0001, 0b0010, 0b0100, 0b0100, 0b0100},
	'8': {0b0110, 0b1001, 0b0110, 0b1001, 0b1001, 0b0110},
	'9': {0b0110, 0b1001, 0b0111, 0b0001, 0b0010, 0b1100},
}

func drawBadge(img *image.RGBA, x, y int, label string, bg, fg color.RGBA) {
	const scale = 2
	const glyphW = 4
	const glyphH = 6
	const gap = 1
	pad := 3
	bw := pad*2 + len(label)*(glyphW+gap)*scale - gap*scale
	bh := pad*2 + glyphH*scale

	b := img.Bounds()
	if x+bw > b.Max.X {
		x = b.Max.X - bw
	}
	if x < b.Min.X {
		x = b.Min.X
	}
	if y+bh > b.Max.Y {
		y = b.Max.Y - bh
	}
	if y < b.Min.Y {
		y = b.Min.Y
	}

	for py := y; py < y+bh && py < b.Max.Y; py++ {
		for px := x; px < x+bw && px < b.Max.X; px++ {
			img.SetRGBA(px, py, bg)
		}
	}

	cx := x + pad
	cy := y + pad
	for _, r := range label {
		glyph, ok := tinyGlyphs[r]
		if !ok {
			cx += (glyphW + gap) * scale
			continue
		}
		for row := 0; row < glyphH; row++ {
			bits := glyph[row]
			for col := 0; col < glyphW; col++ {
				if (bits>>(glyphW-1-col))&1 == 1 {
					for dy := 0; dy < scale; dy++ {
						for dx := 0; dx < scale; dx++ {
							px := cx + col*scale + dx
							py := cy + row*scale + dy
							if px >= b.Min.X && px < b.Max.X && py >= b.Min.Y && py < b.Max.Y {
								img.SetRGBA(px, py, fg)
							}
						}
					}
				}
			}
		}
		cx += (glyphW + gap) * scale
	}
}
