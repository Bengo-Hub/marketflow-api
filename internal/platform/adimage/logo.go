package adimage

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"

	xdraw "golang.org/x/image/draw"
)

// logoMargin is the empty space around a fitted logo: the platforms round the corners of a logo.
const logoMargin = 1.12

// FitLogo puts the whole logo in the middle of a canvas of the given ratio (width/height), at most
// 1200 wide, as JPEG. A logo is never cropped: a wide wordmark cut to a square lost its ends. The
// canvas takes the logo's own background; a see-through logo gets white, or near black when the
// logo itself is light.
func FitLogo(img image.Image, ratio float64, minW, minH int) ([]byte, error) {
	b := img.Bounds()
	w, h := float64(b.Dx())*logoMargin, float64(b.Dy())*logoMargin
	cw, ch := w, w/ratio
	if ch < h {
		cw, ch = h*ratio, h
	}
	if cw < float64(minW) || ch < float64(minH) {
		return nil, fmt.Errorf("the logo is too small (needs %d by %d pixels)", minW, minH)
	}
	scale := 1.0
	if cw > 1200 {
		scale = 1200 / cw
	}
	outW, outH := int(cw*scale+0.5), int(ch*scale+0.5)
	lw, lh := int(float64(b.Dx())*scale), int(float64(b.Dy())*scale)
	dst := image.NewRGBA(image.Rect(0, 0, outW, outH))
	draw.Draw(dst, dst.Bounds(), image.NewUniform(logoBackground(img)), image.Point{}, draw.Src)
	x, y := (outW-lw)/2, (outH-lh)/2
	xdraw.CatmullRom.Scale(dst, image.Rect(x, y, x+lw, y+lh), img, b, xdraw.Over, nil)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 92}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func logoBackground(img image.Image) color.Color {
	b := img.Bounds()
	if c := color.NRGBAModel.Convert(img.At(b.Min.X, b.Min.Y)).(color.NRGBA); c.A == 255 {
		return c
	}
	var sum, n float64
	step := max(1, max(b.Dx(), b.Dy())/200)
	for y := b.Min.Y; y < b.Max.Y; y += step {
		for x := b.Min.X; x < b.Max.X; x += step {
			c := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
			if c.A < 128 {
				continue
			}
			sum += 0.299*float64(c.R) + 0.587*float64(c.G) + 0.114*float64(c.B)
			n++
		}
	}
	if n > 0 && sum/n > 200 {
		return color.NRGBA{R: 17, G: 17, B: 17, A: 255}
	}
	return color.White
}
