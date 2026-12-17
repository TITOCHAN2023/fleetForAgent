package desktop

import (
	"image"
	"image/color"
	"testing"
)

func watchCanvas(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = 250, 250, 250, 255
	}
	return img
}

func fillRect(img *image.RGBA, x, y, w, h int, c color.RGBA) {
	for yy := y; yy < y+h; yy++ {
		for xx := x; xx < x+w; xx++ {
			img.SetRGBA(xx, yy, c)
		}
	}
}

var ink = color.RGBA{R: 20, G: 20, B: 20, A: 255}

// drawWord paints n glyph-like marks (thin strokes, 9 px apart) at x, y.
func drawWord(img *image.RGBA, x, y, n int) {
	for i := 0; i < n; i++ {
		gx := x + i*9
		fillRect(img, gx, y, 2, 14, ink)   // stem
		fillRect(img, gx, y+12, 7, 2, ink) // foot
	}
}

func TestWatchSeesTypedCharacters(t *testing.T) {
	a := watchCanvas(1920, 1080)
	b := watchCanvas(1920, 1080)
	drawWord(b, 600, 500, 2)
	d := Diff(Signature(a), Signature(b))
	if !d.Significant() {
		t.Fatalf("two typed characters not seen: %+v", d)
	}
	if d.Box[0] > 600.0/1920 || d.Box[2] < 615.0/1920 {
		t.Fatalf("box %v does not cover the glyphs", d.Box)
	}
}

func TestWatchSeesOneTypedCharacterWithCaretMove(t *testing.T) {
	a := watchCanvas(1280, 800)
	fillRect(a, 400, 300, 2, 18, ink) // caret before
	b := watchCanvas(1280, 800)
	drawWord(b, 400, 302, 1)
	fillRect(b, 410, 300, 2, 18, ink) // caret after
	if d := Diff(Signature(a), Signature(b)); !d.Significant() {
		t.Fatalf("typed character not seen: %+v", d)
	}
}

func TestWatchIgnoresCaretBlink(t *testing.T) {
	a := watchCanvas(1920, 1080)
	b := watchCanvas(1920, 1080)
	fillRect(b, 801, 400, 2, 20, ink)
	d := Diff(Signature(a), Signature(b))
	if d.Changed == 0 {
		t.Fatalf("caret not registered at all: %+v", d)
	}
	if d.Significant() || !d.Caret {
		t.Fatalf("caret blink counted as a change: %+v", d)
	}
}

func TestWatchSizeChangeIsChange(t *testing.T) {
	d := Diff(Signature(watchCanvas(640, 360)), Signature(watchCanvas(320, 180)))
	if !d.Significant() || d.Box != [4]float64{0, 0, 1, 1} {
		t.Fatalf("size change: %+v", d)
	}
}

func TestWatchCapsHugeGrid(t *testing.T) {
	s := Signature(watchCanvas(8192, 4608))
	if s.GW*s.GH > watchMaxCells || len(s.Cells) != s.GW*s.GH {
		t.Fatalf("grid %dx%d over cap", s.GW, s.GH)
	}
}

func BenchmarkSignature1080p(b *testing.B) {
	img := watchCanvas(1920, 1080)
	for i := 0; i < b.N; i++ {
		Signature(img)
	}
}
