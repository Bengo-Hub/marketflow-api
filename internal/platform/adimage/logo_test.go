package adimage

import (
	"bytes"
	"image"
	"image/color"
	"math"
	"strings"
	"testing"
)

func wordmark(w, h int, c color.NRGBA) *image.NRGBA {
	m := image.NewNRGBA(image.Rect(0, 0, w, h)) // see-through
	for y := h / 4; y < h*3/4; y++ {
		for x := 0; x < w; x++ {
			m.SetNRGBA(x, y, c)
		}
	}
	return m
}

func TestFitLogoKeepsTheWholeLogo(t *testing.T) {
	logo := wordmark(800, 200, color.NRGBA{R: 140, A: 255})
	for _, ratio := range []float64{1, 4} {
		raw, err := FitLogo(logo, ratio, 128, 128)
		if err != nil {
			t.Fatal(err)
		}
		out, _, err := image.Decode(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		b := out.Bounds()
		if got := float64(b.Dx()) / float64(b.Dy()); math.Abs(got-ratio) > 0.02 {
			t.Errorf("ratio %.2f, want %.0f", got, ratio)
		}
		red := func(x int) bool { r, g, _, _ := out.At(x, b.Dy()/2).RGBA(); return r>>8 > 100 && g>>8 < 80 }
		left, right := -1, -1
		for x := 0; x < b.Dx(); x++ {
			if red(x) {
				if left < 0 {
					left = x
				}
				right = x
			}
		}
		if width := right - left + 1; left <= 0 || right >= b.Dx()-1 || width < 780 {
			t.Errorf("ratio %.0f: the logo spans %d to %d of %d, want all of it with a margin", ratio, left, right, b.Dx())
		}
	}
}

// A see-through logo is also laid on the colours it reads on; one with its own background is not.
func TestLogoVersions(t *testing.T) {
	names := func(m image.Image, brand string) string {
		list, err := LogoVersions(m, 1, 128, 128, brand)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, v := range list {
			out = append(out, v.Name)
		}
		return strings.Join(out, "|")
	}
	mid := wordmark(400, 200, color.NRGBA{R: 140, G: 140, B: 140, A: 255})
	if got := names(mid, "#ffffff"); got != "Your logo, shown whole|With more space around it|On a dark background" {
		t.Errorf("a mid grey see-through logo: %s", got)
	}
	light := wordmark(400, 200, color.NRGBA{R: 250, G: 250, B: 250, A: 255})
	if got := names(light, "#1f7a4d"); got != "Your logo, shown whole|With more space around it|On your brand colour" {
		t.Errorf("a light see-through logo: %s", got)
	}
	boxed := image.NewNRGBA(image.Rect(0, 0, 400, 200))
	for i := range boxed.Pix {
		boxed.Pix[i] = 255
	}
	if got := names(boxed, "#1f7a4d"); got != "Your logo, shown whole|With more space around it" {
		t.Errorf("a logo with its own background: %s", got)
	}
}

func TestFitLogoBackgroundAndSize(t *testing.T) {
	corner := func(m image.Image) uint32 {
		raw, err := FitLogo(m, 1, 128, 128)
		if err != nil {
			t.Fatal(err)
		}
		out, _, _ := image.Decode(bytes.NewReader(raw))
		r, _, _, _ := out.At(1, 1).RGBA()
		return r >> 8
	}
	if c := corner(wordmark(400, 200, color.NRGBA{R: 20, G: 20, B: 20, A: 255})); c < 240 {
		t.Errorf("a dark see-through logo sits on %d, want white", c)
	}
	if c := corner(wordmark(400, 200, color.NRGBA{R: 255, G: 255, B: 255, A: 255})); c > 40 {
		t.Errorf("a white see-through logo sits on %d, want dark", c)
	}
	if _, err := FitLogo(wordmark(60, 30, color.NRGBA{A: 255}), 1, 128, 128); err == nil {
		t.Error("a 60 pixel logo was accepted")
	}
}
