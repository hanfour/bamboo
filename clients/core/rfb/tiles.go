// SPDX-License-Identifier: Apache-2.0

package rfb

import "math/bits"

// TileSize is the edge of a damage tile in pixels. ZRLE uses the same
// size, so a dirty tile maps onto one ZRLE tile.
const TileSize = 64

// Frame is a view on BGRX pixels.
type Frame struct {
	Pix    []byte
	Stride int
	W, H   int
}

// TileSet marks tiles of a W x H framebuffer.
type TileSet struct {
	W, H       int
	Cols, Rows int
	words      []uint64
}

// NewTileSet returns an empty set for a w x h framebuffer.
func NewTileSet(w, h int) *TileSet {
	cols := (w + TileSize - 1) / TileSize
	rows := (h + TileSize - 1) / TileSize
	return &TileSet{W: w, H: h, Cols: cols, Rows: rows, words: make([]uint64, (cols*rows+63)/64)}
}

// Set marks tile (tx, ty).
func (t *TileSet) Set(tx, ty int) {
	i := ty*t.Cols + tx
	t.words[i>>6] |= 1 << (i & 63)
}

// Unset clears tile (tx, ty).
func (t *TileSet) Unset(tx, ty int) {
	i := ty*t.Cols + tx
	t.words[i>>6] &^= 1 << (i & 63)
}

// Has reports whether tile (tx, ty) is marked.
func (t *TileSet) Has(tx, ty int) bool {
	i := ty*t.Cols + tx
	return t.words[i>>6]&(1<<(i&63)) != 0
}

// SetAll marks every tile.
func (t *TileSet) SetAll() {
	for ty := 0; ty < t.Rows; ty++ {
		for tx := 0; tx < t.Cols; tx++ {
			t.Set(tx, ty)
		}
	}
}

// SetRect marks every tile that r touches.
func (t *TileSet) SetRect(r Rect) {
	r = r.Intersect(Rect{W: t.W, H: t.H})
	if r.Empty() {
		return
	}
	for ty := r.Y / TileSize; ty <= (r.Y+r.H-1)/TileSize; ty++ {
		for tx := r.X / TileSize; tx <= (r.X+r.W-1)/TileSize; tx++ {
			t.Set(tx, ty)
		}
	}
}

// Clear unmarks every tile.
func (t *TileSet) Clear() {
	clear(t.words)
}

// Empty reports whether no tile is marked.
func (t *TileSet) Empty() bool {
	for _, w := range t.words {
		if w != 0 {
			return false
		}
	}
	return true
}

// Count returns the number of marked tiles.
func (t *TileSet) Count() int {
	n := 0
	for _, w := range t.words {
		n += bits.OnesCount64(w)
	}
	return n
}

// Or adds every tile of o. Both sets must describe the same size.
func (t *TileSet) Or(o *TileSet) {
	if o == nil || len(o.words) != len(t.words) {
		return
	}
	for i, w := range o.words {
		t.words[i] |= w
	}
}

// AndNot removes every tile of o.
func (t *TileSet) AndNot(o *TileSet) {
	if o == nil || len(o.words) != len(t.words) {
		return
	}
	for i, w := range o.words {
		t.words[i] &^= w
	}
}

// Clone returns a copy.
func (t *TileSet) Clone() *TileSet {
	c := *t
	c.words = append([]uint64(nil), t.words...)
	return &c
}

// Take moves up to limit tiles into a new set, in row order, and
// removes them from t.
func (t *TileSet) Take(limit int) *TileSet {
	out := NewTileSet(t.W, t.H)
	for i := range t.words {
		for t.words[i] != 0 && limit > 0 {
			b := uint64(1) << bits.TrailingZeros64(t.words[i])
			t.words[i] &^= b
			out.words[i] |= b
			limit--
		}
		if limit == 0 {
			break
		}
	}
	return out
}

// Bounds returns the pixel rectangle of tile (tx, ty), clipped to the
// framebuffer.
func (t *TileSet) Bounds(tx, ty int) Rect {
	return t.span(tx, ty, 1, 1)
}

func (t *TileSet) span(tx, ty, cols, rows int) Rect {
	x, y := tx*TileSize, ty*TileSize
	w, h := cols*TileSize, rows*TileSize
	if x+w > t.W {
		w = t.W - x
	}
	if y+h > t.H {
		h = t.H - y
	}
	return Rect{X: x, Y: y, W: w, H: h}
}

// palette counts distinct colours with a small open-addressing table.
type palette struct {
	keys   [1024]uint32 // colour + 1; zero is empty
	idx    [1024]uint16
	colors [256]uint32
	n      int
}

func (p *palette) reset() {
	clear(p.keys[:])
	p.n = 0
}

// add returns the index of rgb. ok is false once more than limit
// colours were seen.
func (p *palette) add(rgb uint32, limit int) (int, bool) {
	h := (rgb * 2654435761) >> 22
	for {
		k := p.keys[h]
		if k == rgb+1 {
			return int(p.idx[h]), true
		}
		if k == 0 {
			if p.n >= limit {
				return 0, false
			}
			p.keys[h] = rgb + 1
			p.idx[h] = uint16(p.n)
			p.colors[p.n] = rgb
			p.n++
			return p.n - 1, true
		}
		h = (h + 1) & 1023
	}
}

func (p *palette) lookup(rgb uint32) int {
	h := (rgb * 2654435761) >> 22
	for {
		if p.keys[h] == rgb+1 {
			return int(p.idx[h])
		}
		h = (h + 1) & 1023
	}
}

// count fills p with the colours of r, stopping after limit. It
// returns false when r holds more than limit colours.
func (p *palette) count(f Frame, r Rect, limit int) bool {
	p.reset()
	prev := uint32(1 << 31)
	for y := r.Y; y < r.Y+r.H; y++ {
		off := y*f.Stride + r.X*4
		row := f.Pix[off : off+r.W*4]
		for x := 0; x < len(row); x += 4 {
			rgb := uint32(row[x]) | uint32(row[x+1])<<8 | uint32(row[x+2])<<16
			if rgb == prev {
				continue
			}
			prev = rgb
			if _, ok := p.add(rgb, limit); !ok {
				return false
			}
		}
	}
	return true
}
