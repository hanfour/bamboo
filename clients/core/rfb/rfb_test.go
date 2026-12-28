// SPDX-License-Identifier: Apache-2.0

package rfb

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"math/rand"
	"net"
	"sync"
	"testing"
	"time"
)

// testFrame paints a desktop-like picture: flat areas, a two-colour
// text block, a 16-colour block, and a noisy photo block.
func testFrame(w, h int, seed int64) Frame {
	rng := rand.New(rand.NewSource(seed))
	f := Frame{Pix: make([]byte, w*h*4), Stride: w * 4, W: w, H: h}
	set := func(x, y int, r, g, b byte) {
		o := y*f.Stride + x*4
		f.Pix[o], f.Pix[o+1], f.Pix[o+2], f.Pix[o+3] = b, g, r, 0xff
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			switch {
			case x < w/3 && y < h/2:
				set(x, y, 0x20, 0x40, 0x80)
			case x < w/3:
				if (x/3+y/5)%2 == 0 {
					set(x, y, 0, 0, 0)
				} else {
					set(x, y, 255, 255, 255)
				}
			case x < 2*w/3 && y < h/2:
				v := byte((x/7 + y/9) % 16 * 16)
				set(x, y, v, 255-v, v/2)
			case x < 2*w/3:
				set(x, y, byte(x*255/w), byte(y*255/h), byte((x+y)&0xff))
			default:
				set(x, y, byte(rng.Intn(256)), byte(rng.Intn(256)), byte(rng.Intn(256)))
			}
		}
	}
	return f
}

// viewer is a small RFB client used to check what the server sends.
type viewer struct {
	conn net.Conn
	br   *bufio.Reader
	pf   PixelFormat
	w, h int
	name string
	// fb holds decoded pixels as 0x00RRGGBB in the client's precision.
	fb       []uint32
	zrle     *inflater
	tight    [4]*inflater
	cursor   *Cursor
	pointer  *[2]int
	resized  bool
	cutTexts chan string
	extMsgs  chan extMsg
	jpegSeen int
}

type extMsg struct {
	flags uint32
	body  []byte
}

// inflater feeds chunks into one long-lived zlib stream.
type inflater struct {
	pr *io.PipeReader
	pw *io.PipeWriter
	zr io.ReadCloser
}

func newInflater() *inflater {
	pr, pw := io.Pipe()
	return &inflater{pr: pr, pw: pw}
}

func (in *inflater) inflate(chunk []byte, n int) ([]byte, error) {
	go func() { _, _ = in.pw.Write(chunk) }()
	if in.zr == nil {
		zr, err := zlib.NewReader(in.pr)
		if err != nil {
			return nil, err
		}
		in.zr = zr
	}
	out := make([]byte, n)
	_, err := io.ReadFull(in.zr, out)
	return out, err
}

// inflateAll reads until the chunk is used up. ZRLE does not say how
// long the plain data is, so the caller parses as it goes.
func (in *inflater) reader(chunk []byte) (io.Reader, error) {
	go func() { _, _ = in.pw.Write(chunk) }()
	if in.zr == nil {
		zr, err := zlib.NewReader(in.pr)
		if err != nil {
			return nil, err
		}
		in.zr = zr
	}
	return in.zr, nil
}

func dialViewer(t *testing.T, conn net.Conn, password string) *viewer {
	t.Helper()
	var cred *Credentials
	if password != "" {
		cred = &Credentials{Password: password}
	}
	if err := ClientHandshake(conn, cred); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	v := &viewer{conn: conn, br: bufio.NewReader(conn), cutTexts: make(chan string, 8), extMsgs: make(chan extMsg, 8)}
	if _, err := conn.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	var init [24]byte
	if _, err := io.ReadFull(v.br, init[:]); err != nil {
		t.Fatal(err)
	}
	v.w = int(binary.BigEndian.Uint16(init[0:]))
	v.h = int(binary.BigEndian.Uint16(init[2:]))
	v.pf = parsePixelFormat(init[4:20])
	name := make([]byte, binary.BigEndian.Uint32(init[20:]))
	if _, err := io.ReadFull(v.br, name); err != nil {
		t.Fatal(err)
	}
	v.name = string(name)
	v.fb = make([]uint32, v.w*v.h)
	return v
}

func (v *viewer) setPixelFormat(pf PixelFormat) error {
	msg := make([]byte, 20)
	msg[0] = msgSetPixelFormat
	pf.marshal(msg[4:])
	v.pf = pf
	_, err := v.conn.Write(msg)
	return err
}

func (v *viewer) setEncodings(encs ...int32) error {
	msg := make([]byte, 4, 4+len(encs)*4)
	msg[0] = msgSetEncodings
	binary.BigEndian.PutUint16(msg[2:], uint16(len(encs)))
	for _, e := range encs {
		msg = binary.BigEndian.AppendUint32(msg, uint32(e))
	}
	_, err := v.conn.Write(msg)
	return err
}

func (v *viewer) request(incremental bool) error {
	msg := make([]byte, 10)
	msg[0] = msgUpdateRequest
	msg[1] = boolByte(incremental)
	binary.BigEndian.PutUint16(msg[6:], uint16(v.w))
	binary.BigEndian.PutUint16(msg[8:], uint16(v.h))
	_, err := v.conn.Write(msg)
	return err
}

// pixel reads one pixel of n bytes in the client's byte order and
// returns it as 0x00RRGGBB scaled to 8 bits.
func (v *viewer) decodeValue(val uint32) uint32 {
	r := (val >> v.pf.RShift) & uint32(v.pf.RMax)
	g := (val >> v.pf.GShift) & uint32(v.pf.GMax)
	b := (val >> v.pf.BShift) & uint32(v.pf.BMax)
	return r<<16 | g<<8 | b
}

func (v *viewer) pixel(b []byte) uint32 {
	var val uint32
	switch v.pf.BPP {
	case 8:
		val = uint32(b[0])
	case 16:
		if v.pf.BigEndian {
			val = uint32(binary.BigEndian.Uint16(b))
		} else {
			val = uint32(binary.LittleEndian.Uint16(b))
		}
	default:
		if v.pf.BigEndian {
			val = binary.BigEndian.Uint32(b)
		} else {
			val = binary.LittleEndian.Uint32(b)
		}
	}
	return v.decodeValue(val)
}

func (v *viewer) cpixelSize() int { return newConverter(v.pf).cpixel }

func (v *viewer) cpixel(b []byte) uint32 {
	c := newConverter(v.pf)
	if c.cpixel == c.bytes {
		return v.pixel(b)
	}
	var full [4]byte
	copy(full[c.cpixelOff:], b[:3])
	return v.pixel(full[:])
}

func (v *viewer) tpixelSize() int { return newConverter(v.pf).tpixel() }

func (v *viewer) tpixel(b []byte) uint32 {
	if newConverter(v.pf).tight24 {
		return uint32(b[0])<<16 | uint32(b[1])<<8 | uint32(b[2])
	}
	return v.pixel(b)
}

func (v *viewer) read(n int) ([]byte, error) {
	b := make([]byte, n)
	_, err := io.ReadFull(v.br, b)
	return b, err
}

func (v *viewer) compactLen() (int, error) {
	n := 0
	for i := 0; i < 3; i++ {
		b, err := v.br.ReadByte()
		if err != nil {
			return 0, err
		}
		if i == 2 {
			n |= int(b) << 14
			break
		}
		n |= int(b&0x7f) << (7 * i)
		if b&0x80 == 0 {
			break
		}
	}
	return n, nil
}

// update reads server messages until one framebuffer update has been
// applied.
func (v *viewer) update() error {
	for {
		t, err := v.br.ReadByte()
		if err != nil {
			return err
		}
		switch t {
		case msgServerCutText:
			h, err := v.read(7)
			if err != nil {
				return err
			}
			l := int32(binary.BigEndian.Uint32(h[3:]))
			if l < 0 {
				body, err := v.read(int(-l))
				if err != nil {
					return err
				}
				v.extMsgs <- extMsg{flags: binary.BigEndian.Uint32(body), body: body[4:]}
				continue
			}
			body, err := v.read(int(l))
			if err != nil {
				return err
			}
			v.cutTexts <- latin1ToUTF8(body)
		case msgFramebufferUpdate:
			h, err := v.read(3)
			if err != nil {
				return err
			}
			n := int(binary.BigEndian.Uint16(h[1:]))
			for i := 0; i < n; i++ {
				if err := v.rect(); err != nil {
					return fmt.Errorf("rect %d: %w", i, err)
				}
			}
			return nil
		default:
			return fmt.Errorf("unexpected message %d", t)
		}
	}
}

func (v *viewer) rect() error {
	h, err := v.read(12)
	if err != nil {
		return err
	}
	r := Rect{
		X: int(binary.BigEndian.Uint16(h[0:])), Y: int(binary.BigEndian.Uint16(h[2:])),
		W: int(binary.BigEndian.Uint16(h[4:])), H: int(binary.BigEndian.Uint16(h[6:])),
	}
	enc := int32(binary.BigEndian.Uint32(h[8:]))
	bpp := int(v.pf.BPP) / 8
	switch enc {
	case encDesktopSize:
		v.w, v.h = r.W, r.H
		v.fb = make([]uint32, v.w*v.h)
		v.resized = true
	case encPointerPos:
		v.pointer = &[2]int{r.X, r.Y}
	case encCursor:
		pix, err := v.read(r.W * r.H * bpp)
		if err != nil {
			return err
		}
		mask, err := v.read((r.W + 7) / 8 * r.H)
		if err != nil {
			return err
		}
		c := &Cursor{W: r.W, H: r.H, HotX: r.X, HotY: r.Y, Pix: make([]byte, r.W*r.H*4)}
		for i := 0; i < r.W*r.H; i++ {
			p := v.pixel(pix[i*bpp:])
			c.Pix[i*4], c.Pix[i*4+1], c.Pix[i*4+2] = byte(p), byte(p>>8), byte(p>>16)
			if mask[(i/r.W)*((r.W+7)/8)+(i%r.W)/8]&(0x80>>(i%r.W%8)) != 0 {
				c.Pix[i*4+3] = 255
			}
		}
		v.cursor = c
	case encCursorAlpha:
		if _, err := v.read(4); err != nil {
			return err
		}
		pix, err := v.read(r.W * r.H * 4)
		if err != nil {
			return err
		}
		c := &Cursor{W: r.W, H: r.H, HotX: r.X, HotY: r.Y, Pix: make([]byte, r.W*r.H*4)}
		for i := 0; i < len(pix); i += 4 {
			c.Pix[i], c.Pix[i+1], c.Pix[i+2], c.Pix[i+3] = pix[i+2], pix[i+1], pix[i], pix[i+3]
		}
		v.cursor = c
	case EncRaw:
		pix, err := v.read(r.W * r.H * bpp)
		if err != nil {
			return err
		}
		for y := 0; y < r.H; y++ {
			for x := 0; x < r.W; x++ {
				v.fb[(r.Y+y)*v.w+r.X+x] = v.pixel(pix[(y*r.W+x)*bpp:])
			}
		}
	case EncZRLE:
		return v.zrleRect(r)
	case EncTight:
		return v.tightRect(r)
	default:
		return fmt.Errorf("unknown encoding %d", enc)
	}
	return nil
}

func (v *viewer) zrleRect(r Rect) error {
	h, err := v.read(4)
	if err != nil {
		return err
	}
	chunk, err := v.read(int(binary.BigEndian.Uint32(h)))
	if err != nil {
		return err
	}
	if v.zrle == nil {
		v.zrle = newInflater()
	}
	zr, err := v.zrle.reader(chunk)
	if err != nil {
		return err
	}
	cp := v.cpixelSize()
	get := func(n int) ([]byte, error) {
		b := make([]byte, n)
		_, err := io.ReadFull(zr, b)
		return b, err
	}
	for ty := r.Y; ty < r.Y+r.H; ty += TileSize {
		for tx := r.X; tx < r.X+r.W; tx += TileSize {
			tw, th := min(TileSize, r.X+r.W-tx), min(TileSize, r.Y+r.H-ty)
			sub, err := get(1)
			if err != nil {
				return err
			}
			switch s := int(sub[0]); {
			case s == 0:
				pix, err := get(tw * th * cp)
				if err != nil {
					return err
				}
				for i := 0; i < tw*th; i++ {
					v.fb[(ty+i/tw)*v.w+tx+i%tw] = v.cpixel(pix[i*cp:])
				}
			case s == 1:
				pix, err := get(cp)
				if err != nil {
					return err
				}
				c := v.cpixel(pix)
				for i := 0; i < tw*th; i++ {
					v.fb[(ty+i/tw)*v.w+tx+i%tw] = c
				}
			case s <= 16:
				palRaw, err := get(s * cp)
				if err != nil {
					return err
				}
				bitsPer := 4
				if s == 2 {
					bitsPer = 1
				} else if s <= 4 {
					bitsPer = 2
				}
				rowBytes := (tw*bitsPer + 7) / 8
				data, err := get(rowBytes * th)
				if err != nil {
					return err
				}
				for y := 0; y < th; y++ {
					for x := 0; x < tw; x++ {
						bit := x * bitsPer
						idx := int(data[y*rowBytes+bit/8]>>(8-bitsPer-bit%8)) & (1<<bitsPer - 1)
						v.fb[(ty+y)*v.w+tx+x] = v.cpixel(palRaw[idx*cp:])
					}
				}
			default:
				return fmt.Errorf("zrle subencoding %d not produced by this server", s)
			}
		}
	}
	return nil
}

func (v *viewer) tightRect(r Rect) error {
	ctl, err := v.br.ReadByte()
	if err != nil {
		return err
	}
	tp := v.tpixelSize()
	switch {
	case ctl&0xf0 == tightFill:
		pix, err := v.read(tp)
		if err != nil {
			return err
		}
		c := v.tpixel(pix)
		for y := 0; y < r.H; y++ {
			for x := 0; x < r.W; x++ {
				v.fb[(r.Y+y)*v.w+r.X+x] = c
			}
		}
		return nil
	case ctl&0xf0 == tightJPEG:
		n, err := v.compactLen()
		if err != nil {
			return err
		}
		data, err := v.read(n)
		if err != nil {
			return err
		}
		img, err := jpeg.Decode(bytes.NewReader(data))
		if err != nil {
			return err
		}
		if img.Bounds().Dx() != r.W || img.Bounds().Dy() != r.H {
			return errors.New("jpeg size mismatch")
		}
		v.jpegSeen++
		for y := 0; y < r.H; y++ {
			for x := 0; x < r.W; x++ {
				cr, cg, cb, _ := img.At(x, y).RGBA()
				v.fb[(r.Y+y)*v.w+r.X+x] = (cr>>8)<<16 | (cg>>8)<<8 | cb>>8
			}
		}
		return nil
	case ctl&0x80 != 0:
		return fmt.Errorf("bad tight control %#x", ctl)
	}
	stream := int(ctl >> 4 & 3)
	var pal []uint32
	rowBytes := r.W * tp
	if ctl&0x40 != 0 {
		filter, err := v.br.ReadByte()
		if err != nil {
			return err
		}
		if filter != 1 {
			return fmt.Errorf("tight filter %d not produced by this server", filter)
		}
		nb, err := v.br.ReadByte()
		if err != nil {
			return err
		}
		raw, err := v.read((int(nb) + 1) * tp)
		if err != nil {
			return err
		}
		for i := 0; i <= int(nb); i++ {
			pal = append(pal, v.tpixel(raw[i*tp:]))
		}
		rowBytes = r.W
		if len(pal) == 2 {
			rowBytes = (r.W + 7) / 8
		}
	}
	size := rowBytes * r.H
	var data []byte
	if size < tightMinToZlib {
		if data, err = v.read(size); err != nil {
			return err
		}
	} else {
		n, err := v.compactLen()
		if err != nil {
			return err
		}
		chunk, err := v.read(n)
		if err != nil {
			return err
		}
		if v.tight[stream] == nil {
			v.tight[stream] = newInflater()
		}
		if data, err = v.tight[stream].inflate(chunk, size); err != nil {
			return err
		}
	}
	for y := 0; y < r.H; y++ {
		for x := 0; x < r.W; x++ {
			var c uint32
			switch {
			case len(pal) == 2:
				c = pal[data[y*rowBytes+x/8]>>(7-x%8)&1]
			case pal != nil:
				c = pal[data[y*rowBytes+x]]
			default:
				c = v.tpixel(data[(y*r.W+x)*tp:])
			}
			v.fb[(r.Y+y)*v.w+r.X+x] = c
		}
	}
	return nil
}

// expect returns what the server should have produced for (x, y).
func (v *viewer) expect(f Frame, x, y int) uint32 {
	c := newConverter(v.pf)
	return v.decodeValue(c.value(rgbAt(f.Pix, y*f.Stride+x*4)))
}

type nopHandler struct {
	mu   sync.Mutex
	keys []uint32
	ptr  [][3]int
	cut  []string
	got  chan struct{}
}

func newNop() *nopHandler { return &nopHandler{got: make(chan struct{}, 64)} }

func (n *nopHandler) Key(down bool, keysym uint32) {
	n.mu.Lock()
	if down {
		n.keys = append(n.keys, keysym)
	}
	n.mu.Unlock()
	n.got <- struct{}{}
}

func (n *nopHandler) Pointer(x, y int, buttons uint8) {
	n.mu.Lock()
	n.ptr = append(n.ptr, [3]int{x, y, int(buttons)})
	n.mu.Unlock()
	n.got <- struct{}{}
}

func (n *nopHandler) CutText(text string) {
	n.mu.Lock()
	n.cut = append(n.cut, text)
	n.mu.Unlock()
	n.got <- struct{}{}
}

// pair starts a server session over a pipe and returns both ends.
func pair(t *testing.T, cfg Config, w, h int) (*Conn, *viewer, *nopHandler) {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	_ = a.SetDeadline(time.Now().Add(20 * time.Second))
	_ = b.SetDeadline(time.Now().Add(20 * time.Second))
	type res struct {
		c   *Conn
		err error
	}
	ch := make(chan res, 1)
	go func() {
		c, err := Accept(a, cfg, w, h)
		ch <- res{c, err}
	}()
	v := dialViewer(t, b, cfg.Password)
	r := <-ch
	if r.err != nil {
		t.Fatalf("accept: %v", r.err)
	}
	h2 := newNop()
	go func() { _ = r.c.Serve(h2) }()
	return r.c, v, h2
}

func waitReady(t *testing.T, c *Conn) bool {
	t.Helper()
	select {
	case <-c.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("no update request arrived")
	}
	ok, full := c.Take()
	if !ok {
		t.Fatal("no credit")
	}
	return full
}

func TestEncodingsRoundTrip(t *testing.T) {
	formats := map[string]PixelFormat{
		"native": NativeFormat,
		"rgb565": {BPP: 16, Depth: 16, TrueColor: true, RMax: 31, GMax: 63, BMax: 31, RShift: 11, GShift: 5, BShift: 0},
		"be32":   {BPP: 32, Depth: 24, BigEndian: true, TrueColor: true, RMax: 255, GMax: 255, BMax: 255, RShift: 16, GShift: 8, BShift: 0},
		"bgr32":  {BPP: 32, Depth: 24, TrueColor: true, RMax: 255, GMax: 255, BMax: 255, RShift: 0, GShift: 8, BShift: 16},
		"hi32":   {BPP: 32, Depth: 24, TrueColor: true, RMax: 255, GMax: 255, BMax: 255, RShift: 24, GShift: 16, BShift: 8},
		"bgr233": {BPP: 8, Depth: 8, TrueColor: true, RMax: 7, GMax: 7, BMax: 3, RShift: 0, GShift: 3, BShift: 6},
	}
	// An odd size exercises partial tiles on both edges.
	const w, h = 333, 207
	f := testFrame(w, h, 1)
	for name, pf := range formats {
		for _, enc := range []int32{EncRaw, EncZRLE, EncTight} {
			t.Run(fmt.Sprintf("%s/%d", name, enc), func(t *testing.T) {
				c, v, _ := pair(t, Config{Name: "desk"}, w, h)
				if v.name != "desk" || v.w != w || v.h != h {
					t.Fatalf("server init: %q %dx%d", v.name, v.w, v.h)
				}
				if err := v.setPixelFormat(pf); err != nil {
					t.Fatal(err)
				}
				if err := v.setEncodings(enc); err != nil {
					t.Fatal(err)
				}
				// Two rounds: the second runs on warm zlib streams.
				for round := 0; round < 2; round++ {
					if err := v.request(false); err != nil {
						t.Fatal(err)
					}
					if full := waitReady(t, c); !full {
						t.Fatal("request was not marked full")
					}
					dirty := NewTileSet(w, h)
					dirty.SetAll()
					errc := make(chan error, 1)
					go func() {
						_, err := c.WriteUpdate(Update{Frame: f, Dirty: dirty})
						errc <- err
					}()
					if err := v.update(); err != nil {
						t.Fatal(err)
					}
					if err := <-errc; err != nil {
						t.Fatal(err)
					}
					for y := 0; y < h; y++ {
						for x := 0; x < w; x++ {
							if got, want := v.fb[y*w+x], v.expect(f, x, y); got != want {
								t.Fatalf("round %d pixel (%d,%d) = %06x, want %06x", round, x, y, got, want)
							}
						}
					}
				}
			})
		}
	}
}

func TestTightJPEGAndLosslessRefresh(t *testing.T) {
	const w, h = 320, 192
	f := testFrame(w, h, 2)
	c, v, _ := pair(t, Config{}, w, h)
	if err := v.setEncodings(EncTight, encQualityLow+8); err != nil {
		t.Fatal(err)
	}
	send := func(lossless bool) EncodeStats {
		if err := v.request(false); err != nil {
			t.Fatal(err)
		}
		waitReady(t, c)
		dirty := NewTileSet(w, h)
		dirty.SetAll()
		type res struct {
			st  EncodeStats
			err error
		}
		ch := make(chan res, 1)
		go func() {
			st, err := c.WriteUpdate(Update{Frame: f, Dirty: dirty, Lossless: lossless})
			ch <- res{st, err}
		}()
		if err := v.update(); err != nil {
			t.Fatal(err)
		}
		r := <-ch
		if r.err != nil {
			t.Fatal(r.err)
		}
		return r.st
	}
	st := send(false)
	if !c.Lossy() || c.QualityLevel() != 8 {
		t.Fatal("viewer quality level was not recorded")
	}
	if v.jpegSeen == 0 || st.Lossy == nil || st.Lossy.Empty() {
		t.Fatal("photo tiles were not sent as JPEG")
	}
	// Flat and text areas must be exact even in lossy mode.
	for y := 0; y < h; y++ {
		for x := 0; x < w/3-TileSize; x++ {
			if got, want := v.fb[y*w+x], v.expect(f, x, y); got != want {
				t.Fatalf("pixel (%d,%d) = %06x, want %06x", x, y, got, want)
			}
		}
	}
	lossyBytes := st.Bytes
	st = send(true)
	if st.Lossy != nil {
		t.Fatal("lossless update reported lossy tiles")
	}
	for i := range v.fb {
		if got, want := v.fb[i], v.expect(f, i%w, i/w); got != want {
			t.Fatalf("after refresh pixel %d = %06x, want %06x", i, got, want)
		}
	}
	if lossyBytes >= st.Bytes {
		t.Fatalf("JPEG update (%d bytes) is not smaller than lossless (%d bytes)", lossyBytes, st.Bytes)
	}
}

func TestIncrementalSendsOnlyDirtyTiles(t *testing.T) {
	const w, h = 256, 256
	f := testFrame(w, h, 3)
	c, v, _ := pair(t, Config{}, w, h)
	if err := v.setEncodings(EncTight); err != nil {
		t.Fatal(err)
	}
	if err := v.request(true); err != nil {
		t.Fatal(err)
	}
	if full := waitReady(t, c); full {
		t.Fatal("incremental request marked full")
	}
	dirty := NewTileSet(w, h)
	dirty.Set(2, 1)
	go func() { _, _ = c.WriteUpdate(Update{Frame: f, Dirty: dirty}) }()
	if err := v.update(); err != nil {
		t.Fatal(err)
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			in := x >= 128 && x < 192 && y >= 64 && y < 128
			got := v.fb[y*w+x]
			if in && got != v.expect(f, x, y) {
				t.Fatalf("dirty pixel (%d,%d) wrong", x, y)
			}
			if !in && got != 0 {
				t.Fatalf("pixel (%d,%d) outside the dirty tile was sent", x, y)
			}
		}
	}
}

func TestCursorResizeAndPointer(t *testing.T) {
	c, v, _ := pair(t, Config{}, 128, 128)
	if err := v.setEncodings(EncRaw, encCursorAlpha, encDesktopSize, encPointerPos); err != nil {
		t.Fatal(err)
	}
	if err := v.request(true); err != nil {
		t.Fatal(err)
	}
	waitReady(t, c)
	cur := &Cursor{W: 2, H: 1, HotX: 1, HotY: 0, Pix: []byte{10, 20, 30, 255, 0, 0, 0, 0}}
	big := testFrame(200, 100, 4)
	go func() {
		_, _ = c.WriteUpdate(Update{Frame: big, Resized: true, Cursor: cur, Pointer: &[2]int{7, 9}})
	}()
	if err := v.update(); err != nil {
		t.Fatal(err)
	}
	if !v.resized || v.w != 200 || v.h != 100 {
		t.Fatalf("resize not applied: %dx%d", v.w, v.h)
	}
	if v.cursor == nil || v.cursor.HotX != 1 || !bytes.Equal(v.cursor.Pix, cur.Pix) {
		t.Fatalf("cursor mismatch: %+v", v.cursor)
	}
	if v.pointer == nil || *v.pointer != [2]int{7, 9} {
		t.Fatalf("pointer position: %v", v.pointer)
	}
}

func TestResizeWithoutSupportFails(t *testing.T) {
	c, v, _ := pair(t, Config{}, 64, 64)
	if err := v.request(true); err != nil {
		t.Fatal(err)
	}
	waitReady(t, c)
	if _, err := c.WriteUpdate(Update{Frame: testFrame(80, 80, 5), Resized: true}); !errors.Is(err, ErrResize) {
		t.Fatalf("err = %v, want ErrResize", err)
	}
}

func TestInputEvents(t *testing.T) {
	_, v, h := pair(t, Config{}, 64, 64)
	key := []byte{msgKeyEvent, 1, 0, 0, 0, 0, 0xff, 0x0d}
	ptr := []byte{msgPointerEvent, 5, 0, 30, 0, 40}
	cut := append([]byte{msgClientCutText, 0, 0, 0, 0, 0, 0, 3}, 'a', 0xe9, 'b')
	for _, m := range [][]byte{key, ptr, cut} {
		if _, err := v.conn.Write(m); err != nil {
			t.Fatal(err)
		}
		<-h.got
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.keys) != 1 || h.keys[0] != 0xff0d {
		t.Fatalf("keys = %v", h.keys)
	}
	if len(h.ptr) != 1 || h.ptr[0] != [3]int{30, 40, 5} {
		t.Fatalf("pointer = %v", h.ptr)
	}
	if len(h.cut) != 1 || h.cut[0] != "aéb" {
		t.Fatalf("cut = %q", h.cut)
	}
}

func TestViewOnlyDropsInput(t *testing.T) {
	c, v, h := pair(t, Config{ViewOnly: true}, 64, 64)
	if _, err := v.conn.Write([]byte{msgKeyEvent, 1, 0, 0, 0, 0, 0, 0x41}); err != nil {
		t.Fatal(err)
	}
	if _, err := v.conn.Write([]byte{msgPointerEvent, 1, 0, 1, 0, 1}); err != nil {
		t.Fatal(err)
	}
	if err := v.request(true); err != nil {
		t.Fatal(err)
	}
	waitReady(t, c) // the request is behind the input in the stream
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.keys)+len(h.ptr) != 0 {
		t.Fatalf("view-only session passed input: %v %v", h.keys, h.ptr)
	}
}

func TestVNCAuth(t *testing.T) {
	_, v, _ := pair(t, Config{Password: "s3cret-pw"}, 32, 32)
	if v.w != 32 {
		t.Fatal("no server init after auth")
	}

	a, b := net.Pipe()
	defer func() { _ = a.Close(); _ = b.Close() }()
	errc := make(chan error, 1)
	go func() {
		_, err := Accept(a, Config{Password: "right"}, 8, 8)
		errc <- err
	}()
	err := ClientHandshake(b, &Credentials{Password: "wrong"})
	var ae *AuthError
	if !errors.As(err, &ae) || !ae.Rejected {
		t.Fatalf("client err = %v, want rejected AuthError", err)
	}
	if err := <-errc; !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("server err = %v, want ErrAuthFailed", err)
	}

	a2, b2 := net.Pipe()
	defer func() { _ = a2.Close(); _ = b2.Close() }()
	go func() { _, _ = Accept(a2, Config{Password: "right"}, 8, 8) }()
	err = ClientHandshake(b2, nil)
	if !errors.As(err, &ae) || ae.Rejected || ae.NeedsUsername() {
		t.Fatalf("err = %v, want a request for a password", err)
	}
}

// Interoperability of the DES step with real servers is covered by
// the x11vnc test in the screen package; this checks the local rules.
func TestVNCEncryptTruncatesPassword(t *testing.T) {
	challenge := []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
	got, err := vncEncrypt("password", challenge)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(got, challenge) {
		t.Fatal("vncEncrypt is the identity")
	}
	long, _ := vncEncrypt("passwordXYZ", challenge)
	if !bytes.Equal(got, long) {
		t.Fatal("password was not truncated to eight bytes")
	}
	other, _ := vncEncrypt("passwore", challenge)
	if bytes.Equal(got, other) {
		t.Fatal("different passwords gave the same response")
	}
}

func TestARDAuth(t *testing.T) {
	for _, tc := range []struct {
		user, pass string
		ok         bool
	}{{"han", "pw", true}, {"han", "bad", false}} {
		a, b := net.Pipe()
		res := make(chan bool, 1)
		go func() {
			ok, _ := serverARDAuth(a, func(u, p string) bool { return u == "han" && p == "pw" })
			res <- ok
		}()
		if err := clientARDAuth(b, tc.user, tc.pass); err != nil {
			t.Fatal(err)
		}
		if got := <-res; got != tc.ok {
			t.Fatalf("%s/%s accepted = %v, want %v", tc.user, tc.pass, got, tc.ok)
		}
		_ = a.Close()
		_ = b.Close()
	}
}

func TestExtendedClipboard(t *testing.T) {
	c, v, h := pair(t, Config{}, 64, 64)
	if err := v.setEncodings(EncRaw, encExtClipboard); err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			if err := v.update(); err != nil {
				return
			}
		}
	}()
	m := <-v.extMsgs
	if m.flags&clipCaps == 0 || m.flags&clipText == 0 {
		t.Fatalf("no caps message: %#x", m.flags)
	}
	// Host to viewer: notify, request, provide.
	const text = "多行\n剪貼簿 ✓"
	if err := c.SetClipboard(text); err != nil {
		t.Fatal(err)
	}
	if m = <-v.extMsgs; m.flags != clipNotify|clipText {
		t.Fatalf("flags = %#x, want notify", m.flags)
	}
	send := func(flags uint32, body []byte) {
		msg := []byte{msgClientCutText, 0, 0, 0}
		msg = binary.BigEndian.AppendUint32(msg, uint32(-int32(4+len(body))))
		msg = binary.BigEndian.AppendUint32(msg, flags)
		if _, err := v.conn.Write(append(msg, body...)); err != nil {
			t.Error(err)
		}
	}
	send(clipRequest|clipText, nil)
	m = <-v.extMsgs
	got, err := unpackClipText(m.body)
	if m.flags != clipProvide|clipText || err != nil || got != text {
		t.Fatalf("provide = %#x %q %v", m.flags, got, err)
	}
	// Viewer to host: notify, then the host asks, then provide.
	send(clipNotify|clipText, nil)
	if m = <-v.extMsgs; m.flags != clipRequest|clipText {
		t.Fatalf("flags = %#x, want request", m.flags)
	}
	send(clipProvide|clipText, packClipText("from viewer ü"))
	<-h.got
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.cut) != 1 || h.cut[0] != "from viewer ü" {
		t.Fatalf("cut = %q", h.cut)
	}
}

func TestLegacyClipboardIsLatin1(t *testing.T) {
	c, v, _ := pair(t, Config{}, 64, 64)
	go func() { _ = v.update() }()
	if err := c.SetClipboard("café 漢"); err != nil {
		t.Fatal(err)
	}
	if got := <-v.cutTexts; got != "café ?" {
		t.Fatalf("cut text = %q", got)
	}
}

func TestRejectsColourMapAndUnknownMessages(t *testing.T) {
	for _, msg := range [][]byte{
		append([]byte{msgSetPixelFormat, 0, 0, 0}, 8, 8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0),
		{99},
	} {
		a, b := net.Pipe()
		done := make(chan error, 1)
		go func() {
			c, err := Accept(a, Config{}, 8, 8)
			if err != nil {
				done <- err
				return
			}
			done <- c.Serve(newNop())
		}()
		_ = b.SetDeadline(time.Now().Add(5 * time.Second))
		v := dialViewer(t, b, "")
		if _, err := v.conn.Write(msg); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err == nil || errors.Is(err, io.EOF) {
			t.Fatalf("Serve err = %v, want a protocol error", err)
		}
		_ = a.Close()
		_ = b.Close()
	}
}

func TestTileSet(t *testing.T) {
	ts := NewTileSet(130, 70)
	if ts.Cols != 3 || ts.Rows != 2 {
		t.Fatalf("grid %dx%d", ts.Cols, ts.Rows)
	}
	ts.SetRect(Rect{X: 60, Y: 60, W: 10, H: 10})
	if ts.Count() != 4 {
		t.Fatalf("count = %d, want 4", ts.Count())
	}
	if b := ts.Bounds(2, 1); b != (Rect{X: 128, Y: 64, W: 2, H: 6}) {
		t.Fatalf("edge tile bounds = %+v", b)
	}
	part := ts.Take(3)
	if part.Count() != 3 || ts.Count() != 1 {
		t.Fatalf("take: %d + %d", part.Count(), ts.Count())
	}
	ts.Or(part)
	ts.AndNot(part)
	if ts.Count() != 1 {
		t.Fatalf("after or/andnot: %d", ts.Count())
	}
}

func benchUpdate(b *testing.B, enc int32, quality int32, seed int64) {
	const w, h = 1920, 1080
	f := testFrame(w, h, seed)
	e := newEncoder(NativeFormat, 0)
	dirty := NewTileSet(w, h)
	dirty.SetAll()
	var out []byte
	b.SetBytes(w * h * 4)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		switch enc {
		case EncTight:
			opt := tightOptions{}
			if quality >= 0 {
				opt.jpegQuality = jpegQuality[quality]
			}
			out, _ = e.encodeTight(out[:0], f, dirty, opt)
		case EncZRLE:
			out, _ = e.encodeZRLE(out[:0], f, dirty)
		default:
			out, _ = e.encodeRaw(out[:0], f, dirty)
		}
	}
	b.ReportMetric(float64(len(out))/1024, "KiB/frame")
}

func BenchmarkTightJPEG1080p(b *testing.B)     { benchUpdate(b, EncTight, 6, 1) }
func BenchmarkTightLossless1080p(b *testing.B) { benchUpdate(b, EncTight, -1, 1) }
func BenchmarkZRLE1080p(b *testing.B)          { benchUpdate(b, EncZRLE, -1, 1) }

// A viewer may take less than a whole piece of a zlib stream before
// the next piece arrives. The unread end of the first must not be
// lost. TigerVNC's server produces such pieces.
func TestChunkInflaterKeepsUnreadInput(t *testing.T) {
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	first := bytes.Repeat([]byte("bamboo screens "), 40)
	second := bytes.Repeat([]byte("over the mesh "), 40)
	_, _ = zw.Write(first)
	_ = zw.Flush()
	cut := buf.Len()
	_, _ = zw.Write(second)
	_ = zw.Flush()

	var ci chunkInflater
	zr, err := ci.feed(buf.Bytes()[:cut])
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(first)+len(second))
	if _, err := io.ReadFull(zr, got[:50]); err != nil {
		t.Fatal(err)
	}
	if zr, err = ci.feed(buf.Bytes()[cut:]); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(zr, got[50:]); err != nil {
		t.Fatalf("second piece: %v", err)
	}
	if !bytes.Equal(got, append(first, second...)) {
		t.Fatal("inflated bytes differ")
	}
}
