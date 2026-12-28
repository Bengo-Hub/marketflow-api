package adimage

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"math"
	"slices"

	xdraw "golang.org/x/image/draw"
)

// logoMargin is the empty space around a fitted logo: the platforms round the corners of a logo.
const logoMargin = 1.12

// FitLogo puts the whole logo in the middle of a canvas of the given ratio (width/height), at most
// 1200 wide, as JPEG. A logo is never cropped: a wide wordmark cut to a square lost its ends. The
// canvas takes the logo's own background; a see-through logo gets white, or near black when the
// logo itself is light.
func FitLogo(img image.Image, ratio float64, minW, minH int) ([]byte, error) {
	return fitLogo(img, ratio, minW, minH, logoMargin, logoBackground(img))
}

// LogoVersion is one layout of a logo, with the words that name it.
type LogoVersion struct {
	Name string
	JPEG []byte
}

// roomyMargin leaves a logo clear of the round frame some placements cut.
const roomyMargin = 1.45

// LogoVersions are the layouts of one logo at a ratio: whole on its own background, whole with more
// space, and, for a see-through logo, on white, on near black and on the brand colour ("#rrggbb",
// "" for none) where it stays readable. A logo with a background of its own keeps it: put on
// another colour it would stand there as a box.
func LogoVersions(img image.Image, ratio float64, minW, minH int, brand string) ([]LogoVersion, error) {
	own := logoBackground(img)
	first, err := fitLogo(img, ratio, minW, minH, logoMargin, own)
	if err != nil {
		return nil, err
	}
	out := []LogoVersion{{"Your logo, shown whole", first}}
	add := func(name string, margin float64, bg color.Color) {
		if data, err := fitLogo(img, ratio, minW, minH, margin, bg); err == nil {
			out = append(out, LogoVersion{name, data})
		}
	}
	add("With more space around it", roomyMargin, own)
	ink, seeThrough := logoInk(img)
	if !seeThrough {
		return out, nil
	}
	used := []color.NRGBA{color.NRGBAModel.Convert(own).(color.NRGBA)}
	for _, v := range []struct {
		name string
		bg   color.NRGBA
	}{{"On white", color.NRGBA{R: 255, G: 255, B: 255, A: 255}}, {"On a dark background", nearBlack}, {"On your brand colour", hexColour(brand)}} {
		if v.bg.A == 0 || slices.Contains(used, v.bg) || math.Abs(luminance(v.bg)-ink) < 90 {
			continue
		}
		used = append(used, v.bg)
		add(v.name, logoMargin, v.bg)
	}
	return out, nil
}

var nearBlack = color.NRGBA{R: 17, G: 17, B: 17, A: 255}

// hexColour reads "#rrggbb"; anything else is the zero colour.
func hexColour(s string) color.NRGBA {
	var c color.NRGBA
	if len(s) != 7 {
		return c
	}
	if _, err := fmt.Sscanf(s, "#%02x%02x%02x", &c.R, &c.G, &c.B); err != nil {
		return color.NRGBA{}
	}
	c.A = 255
	return c
}

func luminance(c color.NRGBA) float64 {
	return 0.299*float64(c.R) + 0.587*float64(c.G) + 0.114*float64(c.B)
}

func fitLogo(img image.Image, ratio float64, minW, minH int, margin float64, bg color.Color) ([]byte, error) {
	b := img.Bounds()
	w, h := float64(b.Dx())*margin, float64(b.Dy())*margin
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
	draw.Draw(dst, dst.Bounds(), image.NewUniform(bg), image.Point{}, draw.Src)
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
	if ink, _ := logoInk(img); ink > 200 {
		return nearBlack
	}
	return color.White
}

// logoInk is the average brightness (0 to 255) of a logo's own pixels, and whether its corner is
// see-through.
func logoInk(img image.Image) (float64, bool) {
	b := img.Bounds()
	corner := color.NRGBAModel.Convert(img.At(b.Min.X, b.Min.Y)).(color.NRGBA)
	var sum, n float64
	step := max(1, max(b.Dx(), b.Dy())/200)
	for y := b.Min.Y; y < b.Max.Y; y += step {
		for x := b.Min.X; x < b.Max.X; x += step {
			c := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
			if c.A < 128 {
				continue
			}
			sum += luminance(c)
			n++
		}
	}
	if n == 0 {
		return 0, corner.A < 255
	}
	return sum / n, corner.A < 255
}
