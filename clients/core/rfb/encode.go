// SPDX-License-Identifier: Apache-2.0

package rfb

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/jpeg"
	"runtime"
	"sync"

	"github.com/klauspost/compress/zlib"
)

const (
	tightMaxWidth  = 2048
	tightMinToZlib = 12
	// A photo span grows at most this many tile rows, so a full-screen
	// video splits into enough rectangles to keep every core busy.
	photoMaxRows = 2
	palMaxRows   = 4
	solidMaxRows = 1 << 20

	tightFill byte = 0x80
	tightJPEG byte = 0x90
)

type tileKind uint8

const (
	kindSolid tileKind = iota + 1
	kindPalette
	kindPhoto
)

// span is a run of tiles that is sent as one rectangle.
type span struct {
	tx, ty     int
	cols, rows int
	kind       tileKind
	color      uint32
}

// zstream is a zlib stream that lives as long as the connection.
type zstream struct {
	buf bytes.Buffer
	w   *zlib.Writer
}

func (z *zstream) deflate(p []byte) []byte {
	z.buf.Reset()
	if z.w == nil {
		// Level 1 is the speed setting. Screen content is dominated
		// by runs and repeats, which it already handles well.
		w, err := zlib.NewWriterLevel(&z.buf, zlib.BestSpeed)
		if err != nil {
			panic(err) // only an invalid level fails
		}
		z.w = w
	}
	_, _ = z.w.Write(p)  // bytes.Buffer does not fail
	_ = z.w.Flush()      // sync flush: the peer can decode all of p
	return z.buf.Bytes() // valid until the next deflate
}

// encoder holds the per-connection compression state.
type encoder struct {
	conv    *converter
	tightZ  [3]zstream // 0 full colour, 1 two colours, 2 indexed
	zrleZ   zstream
	pal     palette
	scratch []byte
	spans   []span
	kinds   []tileKind
	colors  []uint32
	workers int
}

// EncodeStats describes one encoded update.
type EncodeStats struct {
	Rects int
	Bytes int
	// Lossy holds the tiles that were sent as JPEG.
	Lossy *TileSet
}

func newEncoder(pf PixelFormat, workers int) *encoder {
	if workers <= 0 {
		workers = runtime.GOMAXPROCS(0)
	}
	return &encoder{conv: newConverter(pf), workers: workers}
}

func (e *encoder) setFormat(pf PixelFormat) {
	e.conv = newConverter(pf)
}

func appendRectHeader(dst []byte, r Rect, enc int32) []byte {
	var h [12]byte
	binary.BigEndian.PutUint16(h[0:], uint16(r.X))
	binary.BigEndian.PutUint16(h[2:], uint16(r.Y))
	binary.BigEndian.PutUint16(h[4:], uint16(r.W))
	binary.BigEndian.PutUint16(h[6:], uint16(r.H))
	binary.BigEndian.PutUint32(h[8:], uint32(enc))
	return append(dst, h[:]...)
}

func appendCompactLen(dst []byte, n int) []byte {
	b := byte(n & 0x7f)
	if n <= 0x7f {
		return append(dst, b)
	}
	dst = append(dst, b|0x80)
	b = byte(n >> 7 & 0x7f)
	if n <= 0x3fff {
		return append(dst, b)
	}
	return append(dst, b|0x80, byte(n>>14))
}

// plan turns the dirty tiles into spans. With classify set, every tile
// is sorted into solid, few-colour, or photo, and only tiles of one
// kind join a span.
func (e *encoder) plan(f Frame, dirty *TileSet, classify bool) []span {
	cols, rows := dirty.Cols, dirty.Rows
	if cap(e.kinds) < cols*rows {
		e.kinds = make([]tileKind, cols*rows)
		e.colors = make([]uint32, cols*rows)
	}
	kinds := e.kinds[:cols*rows]
	colors := e.colors[:cols*rows]
	for ty := 0; ty < rows; ty++ {
		for tx := 0; tx < cols; tx++ {
			i := ty*cols + tx
			if !dirty.Has(tx, ty) {
				kinds[i] = 0
				continue
			}
			if !classify {
				kinds[i] = kindPalette
				continue
			}
			switch ok := e.pal.count(f, dirty.Bounds(tx, ty), 256); {
			case !ok:
				kinds[i] = kindPhoto
			case e.pal.n == 1:
				kinds[i] = kindSolid
				colors[i] = e.pal.colors[0]
			default:
				kinds[i] = kindPalette
			}
		}
	}

	spans := e.spans[:0]
	// open[i] is the index of a span that ended in the previous row
	// and may still grow downwards.
	var open, next []int
	for ty := 0; ty < rows; ty++ {
		next = next[:0]
		for tx := 0; tx < cols; {
			i := ty*cols + tx
			k := kinds[i]
			if k == 0 {
				tx++
				continue
			}
			start := tx
			for tx < cols && kinds[ty*cols+tx] == k &&
				(k != kindSolid || colors[ty*cols+tx] == colors[i]) &&
				(tx-start+1)*TileSize <= tightMaxWidth {
				tx++
			}
			merged := false
			for _, si := range open {
				s := &spans[si]
				if s.tx == start && s.cols == tx-start && s.kind == k &&
					(k != kindSolid || s.color == colors[i]) && s.rows < maxRows(k) {
					s.rows++
					next = append(next, si)
					merged = true
					break
				}
			}
			if !merged {
				spans = append(spans, span{tx: start, ty: ty, cols: tx - start, rows: 1, kind: k, color: colors[i]})
				next = append(next, len(spans)-1)
			}
		}
		open, next = next, open
	}
	e.spans = spans
	return spans
}

func maxRows(k tileKind) int {
	switch k {
	case kindSolid:
		return solidMaxRows
	case kindPhoto:
		return photoMaxRows
	default:
		return palMaxRows
	}
}

func (e *encoder) grow(n int) []byte {
	if cap(e.scratch) < n {
		e.scratch = make([]byte, n)
	}
	return e.scratch[:n]
}

// encodeRaw appends every span as a Raw rectangle.
func (e *encoder) encodeRaw(dst []byte, f Frame, dirty *TileSet) ([]byte, int) {
	spans := e.plan(f, dirty, false)
	for _, s := range spans {
		r := dirty.span(s.tx, s.ty, s.cols, s.rows)
		dst = appendRectHeader(dst, r, EncRaw)
		dst = e.appendPixels(dst, f, r)
	}
	return dst, len(spans)
}

func (e *encoder) appendPixels(dst []byte, f Frame, r Rect) []byte {
	if e.conv.native {
		for y := r.Y; y < r.Y+r.H; y++ {
			off := y*f.Stride + r.X*4
			dst = append(dst, f.Pix[off:off+r.W*4]...)
		}
		return dst
	}
	n := len(dst)
	dst = append(dst, make([]byte, r.W*r.H*e.conv.bytes)...)
	for y := r.Y; y < r.Y+r.H; y++ {
		off := y*f.Stride + r.X*4
		for x := 0; x < r.W; x++ {
			n += e.conv.put(dst[n:], rgbAt(f.Pix, off+x*4))
		}
	}
	return dst
}

// encodeZRLE appends every span as a ZRLE rectangle.
func (e *encoder) encodeZRLE(dst []byte, f Frame, dirty *TileSet) ([]byte, int) {
	spans := e.plan(f, dirty, false)
	cp := e.conv.cpixel
	for _, s := range spans {
		r := dirty.span(s.tx, s.ty, s.cols, s.rows)
		raw := e.grow(0)
		for ty := r.Y; ty < r.Y+r.H; ty += TileSize {
			for tx := r.X; tx < r.X+r.W; tx += TileSize {
				t := Rect{X: tx, Y: ty, W: min(TileSize, r.X+r.W-tx), H: min(TileSize, r.Y+r.H-ty)}
				raw = e.zrleTile(raw, f, t, cp)
			}
		}
		e.scratch = raw
		z := e.zrleZ.deflate(raw)
		dst = appendRectHeader(dst, r, EncZRLE)
		dst = binary.BigEndian.AppendUint32(dst, uint32(len(z)))
		dst = append(dst, z...)
	}
	return dst, len(spans)
}

func (e *encoder) zrleTile(dst []byte, f Frame, t Rect, cp int) []byte {
	var px [4]byte
	if e.pal.count(f, t, 16) {
		n := e.pal.n
		if n == 1 {
			dst = append(dst, 1)
			k := e.conv.putC(px[:], e.pal.colors[0])
			return append(dst, px[:k]...)
		}
		dst = append(dst, byte(n))
		for i := 0; i < n; i++ {
			k := e.conv.putC(px[:], e.pal.colors[i])
			dst = append(dst, px[:k]...)
		}
		bitsPer := 4
		switch {
		case n == 2:
			bitsPer = 1
		case n <= 4:
			bitsPer = 2
		}
		for y := t.Y; y < t.Y+t.H; y++ {
			off := y*f.Stride + t.X*4
			var acc byte
			used := 0
			for x := 0; x < t.W; x++ {
				idx := e.pal.lookup(rgbAt(f.Pix, off+x*4))
				acc = acc<<bitsPer | byte(idx)
				used += bitsPer
				if used == 8 {
					dst = append(dst, acc)
					acc, used = 0, 0
				}
			}
			if used > 0 {
				dst = append(dst, acc<<(8-used))
			}
		}
		return dst
	}
	dst = append(dst, 0)
	n := len(dst)
	dst = append(dst, make([]byte, t.W*t.H*cp)...)
	for y := t.Y; y < t.Y+t.H; y++ {
		off := y*f.Stride + t.X*4
		for x := 0; x < t.W; x++ {
			n += e.conv.putC(dst[n:], rgbAt(f.Pix, off+x*4))
		}
	}
	return dst
}

var rgbaPool = sync.Pool{New: func() any { return new(image.RGBA) }}

// jpegRect compresses r. The alpha byte is set so the encoder's RGBA
// fast path applies.
func jpegRect(f Frame, r Rect, quality int) []byte {
	img, _ := rgbaPool.Get().(*image.RGBA)
	defer rgbaPool.Put(img)
	n := r.W * r.H * 4
	if cap(img.Pix) < n {
		img.Pix = make([]byte, n)
	}
	img.Pix = img.Pix[:n]
	img.Stride = r.W * 4
	img.Rect = image.Rect(0, 0, r.W, r.H)
	for y := 0; y < r.H; y++ {
		src := f.Pix[(r.Y+y)*f.Stride+r.X*4:]
		dst := img.Pix[y*img.Stride : (y+1)*img.Stride]
		for x := 0; x < len(dst); x += 4 {
			dst[x] = src[x+2]
			dst[x+1] = src[x+1]
			dst[x+2] = src[x]
			dst[x+3] = 0xff
		}
	}
	var buf bytes.Buffer
	buf.Grow(n / 8)
	// Encode fails only when the writer fails or the image is larger
	// than 65535 pixels on a side; neither can happen here.
	_ = jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality})
	return buf.Bytes()
}

// tightOptions selects how photo spans are sent.
type tightOptions struct {
	// jpegQuality is 1-100, or 0 to send photo spans without loss.
	jpegQuality int
}

// encodeTight appends every span as a Tight rectangle. JPEG spans are
// compressed on all cores; the zlib spans keep their stream order.
func (e *encoder) encodeTight(dst []byte, f Frame, dirty *TileSet, opt tightOptions) ([]byte, EncodeStats) {
	spans := e.plan(f, dirty, true)
	st := EncodeStats{Rects: len(spans)}
	lossy := opt.jpegQuality > 0 && e.conv.bytes >= 2

	var jpegs [][]byte
	var wg sync.WaitGroup
	if lossy {
		jpegs = make([][]byte, len(spans))
		sem := make(chan struct{}, e.workers)
		for i, s := range spans {
			if s.kind != kindPhoto {
				continue
			}
			if st.Lossy == nil {
				st.Lossy = NewTileSet(dirty.W, dirty.H)
			}
			for ty := s.ty; ty < s.ty+s.rows; ty++ {
				for tx := s.tx; tx < s.tx+s.cols; tx++ {
					st.Lossy.Set(tx, ty)
				}
			}
			r := dirty.span(s.tx, s.ty, s.cols, s.rows)
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer wg.Done()
				jpegs[i] = jpegRect(f, r, opt.jpegQuality)
				<-sem
			}()
		}
	}

	// The zlib spans are written into dst as they are produced; a JPEG
	// span leaves a marker that is filled in once the workers finish.
	type hole struct{ at, span int }
	var holes []hole
	for i, s := range spans {
		r := dirty.span(s.tx, s.ty, s.cols, s.rows)
		switch {
		case s.kind == kindSolid:
			dst = e.tightFill(dst, r, s.color)
		case s.kind == kindPhoto && lossy:
			holes = append(holes, hole{at: len(dst), span: i})
		case s.kind == kindPhoto:
			dst = e.tightFull(dst, f, r)
		default:
			dst = e.tightPalette(dst, f, r)
		}
	}
	if len(holes) == 0 {
		return dst, st
	}
	wg.Wait()
	extra := 0
	for _, h := range holes {
		extra += 12 + 1 + 3 + len(jpegs[h.span])
	}
	out := make([]byte, 0, len(dst)+extra)
	prev := 0
	for _, h := range holes {
		out = append(out, dst[prev:h.at]...)
		prev = h.at
		s := spans[h.span]
		out = appendRectHeader(out, dirty.span(s.tx, s.ty, s.cols, s.rows), EncTight)
		out = append(out, tightJPEG)
		out = appendCompactLen(out, len(jpegs[h.span]))
		out = append(out, jpegs[h.span]...)
	}
	out = append(out, dst[prev:]...)
	return out, st
}

func (e *encoder) tightFill(dst []byte, r Rect, rgb uint32) []byte {
	var px [4]byte
	dst = appendRectHeader(dst, r, EncTight)
	dst = append(dst, tightFill)
	n := e.conv.putT(px[:], rgb)
	return append(dst, px[:n]...)
}

// tightData appends data on the given zlib stream.
func (e *encoder) tightData(dst []byte, stream int, data []byte) []byte {
	if len(data) < tightMinToZlib {
		return append(dst, data...)
	}
	z := e.tightZ[stream].deflate(data)
	dst = appendCompactLen(dst, len(z))
	return append(dst, z...)
}

func (e *encoder) tightFull(dst []byte, f Frame, r Rect) []byte {
	tp := e.conv.tpixel()
	raw := e.grow(r.W * r.H * tp)
	n := 0
	for y := r.Y; y < r.Y+r.H; y++ {
		off := y*f.Stride + r.X*4
		if e.conv.tight24 {
			row := f.Pix[off : off+r.W*4]
			for x := 0; x < len(row); x += 4 {
				raw[n] = row[x+2]
				raw[n+1] = row[x+1]
				raw[n+2] = row[x]
				n += 3
			}
			continue
		}
		for x := 0; x < r.W; x++ {
			n += e.conv.putT(raw[n:], rgbAt(f.Pix, off+x*4))
		}
	}
	dst = appendRectHeader(dst, r, EncTight)
	dst = append(dst, 0x00) // stream 0, copy filter
	return e.tightData(dst, 0, raw[:n])
}

func (e *encoder) tightPalette(dst []byte, f Frame, r Rect) []byte {
	if !e.pal.count(f, r, 256) {
		return e.tightFull(dst, f, r)
	}
	n := e.pal.n
	if n == 1 {
		return e.tightFill(dst, r, e.pal.colors[0])
	}
	var px [4]byte
	dst = appendRectHeader(dst, r, EncTight)
	stream := 2
	if n == 2 {
		stream = 1
	}
	dst = append(dst, byte(stream<<4)|0x40, 0x01, byte(n-1))
	for i := 0; i < n; i++ {
		k := e.conv.putT(px[:], e.pal.colors[i])
		dst = append(dst, px[:k]...)
	}
	var raw []byte
	if n == 2 {
		rowBytes := (r.W + 7) / 8
		raw = e.grow(rowBytes * r.H)
		clear(raw)
		c1 := e.pal.colors[1]
		for y := 0; y < r.H; y++ {
			off := (r.Y+y)*f.Stride + r.X*4
			out := raw[y*rowBytes:]
			for x := 0; x < r.W; x++ {
				if rgbAt(f.Pix, off+x*4) == c1 {
					out[x>>3] |= 0x80 >> (x & 7)
				}
			}
		}
	} else {
		raw = e.grow(r.W * r.H)
		i := 0
		prev, prevIdx := uint32(1<<31), 0
		for y := r.Y; y < r.Y+r.H; y++ {
			off := y*f.Stride + r.X*4
			for x := 0; x < r.W; x++ {
				rgb := rgbAt(f.Pix, off+x*4)
				if rgb != prev {
					prev, prevIdx = rgb, e.pal.lookup(rgb)
				}
				raw[i] = byte(prevIdx)
				i++
			}
		}
	}
	return e.tightData(dst, stream, raw)
}

// appendCursor appends a cursor pseudo-rectangle. With alpha set the
// CursorWithAlpha layout is used; otherwise the classic one-bit mask.
func (e *encoder) appendCursor(dst []byte, c *Cursor, alpha bool) []byte {
	r := Rect{X: c.HotX, Y: c.HotY, W: c.W, H: c.H}
	if alpha {
		dst = appendRectHeader(dst, r, encCursorAlpha)
		dst = binary.BigEndian.AppendUint32(dst, uint32(EncRaw))
		for i := 0; i+3 < len(c.Pix); i += 4 {
			a := uint32(c.Pix[i+3])
			dst = append(dst,
				byte((uint32(c.Pix[i+2])*a+127)/255),
				byte((uint32(c.Pix[i+1])*a+127)/255),
				byte((uint32(c.Pix[i])*a+127)/255),
				byte(a))
		}
		return dst
	}
	dst = appendRectHeader(dst, r, encCursor)
	var px [4]byte
	for i := 0; i+3 < len(c.Pix); i += 4 {
		n := e.conv.put(px[:], uint32(c.Pix[i])|uint32(c.Pix[i+1])<<8|uint32(c.Pix[i+2])<<16)
		dst = append(dst, px[:n]...)
	}
	rowBytes := (c.W + 7) / 8
	mask := make([]byte, rowBytes*c.H)
	for y := 0; y < c.H; y++ {
		for x := 0; x < c.W; x++ {
			if c.Pix[(y*c.W+x)*4+3] >= 128 {
				mask[y*rowBytes+x>>3] |= 0x80 >> (x & 7)
			}
		}
	}
	return append(dst, mask...)
}
