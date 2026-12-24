package desktop

import "image"

// Screen watch: a fine luminance grid used to tell "the screen changed" and
// "the screen settled" without encoding or sending an image.
//
// Cells are about watchCell capture pixels square, so a few typed characters
// or a label update show up. (A 32x20 grid of tile means, the earlier design,
// averaged a typed word away: on a 1080p screen one tile is ~60x54 px and a
// short word moved its mean by a level or two.) A blinking text caret is the
// one small change that means nothing; Diff recognises its shape and leaves
// it out (see caretLike).

const (
	watchCell  = 4  // cell edge in capture pixels
	watchStep  = 2  // sample every 2nd pixel inside a cell, both axes
	watchDelta = 10 // mean luma change (0..255) that counts a cell as changed
	// A change no wider than watchCaretCols cells and no taller than
	// watchCaretRows cells is a caret blink, not a UI change.
	watchCaretCols = 2
	watchCaretRows = 16
	// watchMaxCells caps the grid so a very large capture stays cheap.
	watchMaxCells = 1 << 20
)

// Sig is the cell-mean luminance grid of one capture.
type Sig struct {
	W, H   int // capture size in pixels
	GW, GH int // grid size in cells
	Cells  []uint8
}

// Signature computes the luminance grid of img.
func Signature(img *image.RGBA) Sig {
	b := img.Bounds()
	s := Sig{W: b.Dx(), H: b.Dy()}
	if s.W <= 0 || s.H <= 0 {
		return s
	}
	cell := watchCell
	for ((s.W+cell-1)/cell)*((s.H+cell-1)/cell) > watchMaxCells {
		cell *= 2
	}
	s.GW, s.GH = (s.W+cell-1)/cell, (s.H+cell-1)/cell
	sum := make([]uint32, s.GW*s.GH)
	cnt := make([]uint16, s.GW*s.GH)
	for y := 0; y < s.H; y += watchStep {
		row := img.Pix[(b.Min.Y+y-img.Rect.Min.Y)*img.Stride:]
		k := (y / cell) * s.GW
		px := row[(b.Min.X-img.Rect.Min.X)*4 : (b.Min.X-img.Rect.Min.X+s.W)*4]
		for cx := 0; cx < s.W; cx += cell {
			end := min(cx+cell, s.W) * 4
			var acc, n uint32
			for i := cx * 4; i < end; i += watchStep * 4 {
				// Rec. 601 luma, integer.
				acc += (77*uint32(px[i]) + 150*uint32(px[i+1]) + 29*uint32(px[i+2])) >> 8
				n++
			}
			sum[k] += acc
			cnt[k] += uint16(n)
			k++
		}
	}
	s.Cells = make([]uint8, len(sum))
	for k := range sum {
		if cnt[k] > 0 {
			s.Cells[k] = uint8(sum[k] / uint32(cnt[k]))
		}
	}
	return s
}

// WatchDiff is the comparison of two signatures.
type WatchDiff struct {
	Changed int // cells over watchDelta
	// Box is the changed area as fractions of the screen (0..1), x0,y0,x1,y1.
	Box [4]float64
	// Caret is set when the only change has the shape of a blinking caret.
	Caret bool
}

// Significant reports a real UI change: at least one changed cell, and not
// just a caret blink.
func (d WatchDiff) Significant() bool { return d.Changed > 0 && !d.Caret }

// Diff compares two signatures. A size change counts as everything changed.
func Diff(a, b Sig) WatchDiff {
	if a.W != b.W || a.H != b.H || a.GW != b.GW || a.GH != b.GH || len(a.Cells) != len(b.Cells) {
		return WatchDiff{Changed: max(1, b.GW*b.GH), Box: [4]float64{0, 0, 1, 1}}
	}
	var d WatchDiff
	minX, minY, maxX, maxY := a.GW, a.GH, -1, -1
	for k := range a.Cells {
		x, y := int(a.Cells[k]), int(b.Cells[k])
		if x-y > watchDelta || y-x > watchDelta {
			d.Changed++
			tx, ty := k%a.GW, k/a.GW
			minX, minY = min(minX, tx), min(minY, ty)
			maxX, maxY = max(maxX, tx), max(maxY, ty)
		}
	}
	if d.Changed > 0 {
		d.Box = [4]float64{
			float64(minX) / float64(a.GW), float64(minY) / float64(a.GH),
			float64(maxX+1) / float64(a.GW), float64(maxY+1) / float64(a.GH),
		}
		d.Caret = caretLike(maxX-minX+1, maxY-minY+1)
	}
	return d
}

// caretLike: a text caret is a thin vertical bar, at most two cells wide (it
// may straddle a cell edge) and about one line tall. A typed character moves
// the caret and draws a glyph, so its change is wider than that.
func caretLike(cols, rows int) bool {
	return cols <= watchCaretCols && rows <= watchCaretRows
}
