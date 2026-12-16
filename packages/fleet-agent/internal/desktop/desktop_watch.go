package desktop

import "image"

// Screen watch: a coarse luminance grid used to tell "the screen changed"
// and "the screen settled" without encoding or sending an image.
//
// The grid averages each tile, so a blinking caret or a small cursor moves a
// tile's mean by only a few levels and stays under watchTileDelta. Real UI
// changes (a menu, a page load, a dialog) move many tiles.

const (
	watchCols      = 32
	watchRows      = 20
	watchStep      = 3 // sample every 3rd pixel in both axes
	watchTileDelta = 4 // mean luminance change (0..255) that counts a tile as changed
	// WatchChangedMin is how many tiles must change to call it a change.
	WatchChangedMin = 2
)

// Sig is the tile-mean luminance grid of one capture.
type Sig struct {
	W, H  int
	Tiles [watchCols * watchRows]uint8
}

// Signature computes the luminance grid of img.
func Signature(img *image.RGBA) Sig {
	var s Sig
	b := img.Bounds()
	s.W, s.H = b.Dx(), b.Dy()
	if s.W <= 0 || s.H <= 0 {
		return s
	}
	var sum [watchCols * watchRows]uint32
	var cnt [watchCols * watchRows]uint32
	for y := 0; y < s.H; y += watchStep {
		ty := y * watchRows / s.H
		row := img.Pix[(b.Min.Y+y-img.Rect.Min.Y)*img.Stride:]
		for x := 0; x < s.W; x += watchStep {
			tx := x * watchCols / s.W
			i := (b.Min.X + x - img.Rect.Min.X) * 4
			r, g, bl := uint32(row[i]), uint32(row[i+1]), uint32(row[i+2])
			// Rec. 601 luma, integer.
			l := (299*r + 587*g + 114*bl) / 1000
			k := ty*watchCols + tx
			sum[k] += l
			cnt[k]++
		}
	}
	for k := range s.Tiles {
		if cnt[k] > 0 {
			s.Tiles[k] = uint8(sum[k] / cnt[k])
		}
	}
	return s
}

// WatchDiff is the comparison of two signatures.
type WatchDiff struct {
	Changed int // tiles over watchTileDelta
	// Box is the changed area as fractions of the screen (0..1), x0,y0,x1,y1.
	Box [4]float64
}

// Diff compares two signatures. A size change counts as everything changed.
func Diff(a, b Sig) WatchDiff {
	if a.W != b.W || a.H != b.H {
		return WatchDiff{Changed: watchCols * watchRows, Box: [4]float64{0, 0, 1, 1}}
	}
	var d WatchDiff
	minX, minY, maxX, maxY := watchCols, watchRows, -1, -1
	for k := range a.Tiles {
		x, y := int(a.Tiles[k]), int(b.Tiles[k])
		if x-y > watchTileDelta || y-x > watchTileDelta {
			d.Changed++
			tx, ty := k%watchCols, k/watchCols
			minX, minY = min(minX, tx), min(minY, ty)
			maxX, maxY = max(maxX, tx), max(maxY, ty)
		}
	}
	if d.Changed > 0 {
		d.Box = [4]float64{
			float64(minX) / watchCols, float64(minY) / watchRows,
			float64(maxX+1) / watchCols, float64(maxY+1) / watchRows,
		}
	}
	return d
}
