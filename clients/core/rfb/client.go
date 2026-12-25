// SPDX-License-Identifier: Apache-2.0

package rfb

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"io"
)

// maxClientDim bounds the framebuffer a server may ask a Client to
// allocate.
const maxClientDim = 16384

// Client is an RFB viewer without a window. It keeps the remote
// framebuffer in memory, which is enough for screenshots, tests and
// automation.
type Client struct {
	rw io.ReadWriter
	br *bufio.Reader

	// Name is the desktop name the server announced.
	Name string
	// W and H are the current desktop size.
	W, H int
	// Pix is the framebuffer as BGRX, W*4 bytes per row.
	Pix []byte
	// Cursor is the last pointer image the server sent.
	Cursor *Cursor
	// HostPointer is the last pointer position the server reported.
	HostPointer *[2]int
	// Clipboard is the last text the server offered in full.
	Clipboard string

	zrle  chunkInflater
	tight [4]chunkInflater
}

// UpdateInfo describes one applied framebuffer update.
type UpdateInfo struct {
	Rects   int
	JPEG    int
	Copies  int
	Resized bool
	// Area is the number of pixels that were redrawn.
	Area int
}

// chunkInflater decodes a zlib stream that arrives in pieces, each
// ending on a sync flush.
type chunkInflater struct {
	in chunkReader
	zr io.ReadCloser
}

// chunkReader is the inflater's input. The inflater stops reading as
// soon as it has produced what was asked for, which can be before the
// last bytes of a piece, so those are kept in front of the next one.
type chunkReader struct {
	buf []byte
	off int
}

func (r *chunkReader) add(chunk []byte) {
	r.buf = append(r.buf[:copy(r.buf, r.buf[r.off:])], chunk...)
	r.off = 0
}

func (r *chunkReader) Read(p []byte) (int, error) {
	if r.off >= len(r.buf) {
		return 0, io.EOF
	}
	n := copy(p, r.buf[r.off:])
	r.off += n
	return n, nil
}

func (r *chunkReader) ReadByte() (byte, error) {
	if r.off >= len(r.buf) {
		return 0, io.EOF
	}
	b := r.buf[r.off]
	r.off++
	return b, nil
}

func (c *chunkInflater) feed(chunk []byte) (io.Reader, error) {
	c.in.add(chunk)
	if c.zr == nil {
		zr, err := zlib.NewReader(&c.in)
		if err != nil {
			return nil, err
		}
		c.zr = zr
	}
	return c.zr, nil
}

// NewClient logs in to the server on rw and asks for the native pixel
// format.
func NewClient(rw io.ReadWriter, cred *Credentials) (*Client, error) {
	if err := ClientHandshake(rw, cred); err != nil {
		return nil, err
	}
	c := &Client{rw: rw, br: bufio.NewReaderSize(rw, 64<<10)}
	if _, err := rw.Write([]byte{1}); err != nil { // shared session
		return nil, err
	}
	var init [24]byte
	if _, err := io.ReadFull(c.br, init[:]); err != nil {
		return nil, err
	}
	nameLen := binary.BigEndian.Uint32(init[20:])
	if nameLen > 4096 {
		return nil, errors.New("rfb: desktop name too long")
	}
	name := make([]byte, nameLen)
	if _, err := io.ReadFull(c.br, name); err != nil {
		return nil, err
	}
	c.Name = string(name)
	if err := c.resize(int(binary.BigEndian.Uint16(init[0:])), int(binary.BigEndian.Uint16(init[2:]))); err != nil {
		return nil, err
	}
	msg := make([]byte, 20)
	msg[0] = msgSetPixelFormat
	NativeFormat.marshal(msg[4:])
	if _, err := rw.Write(msg); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Client) resize(w, h int) error {
	if w <= 0 || h <= 0 || w > maxClientDim || h > maxClientDim {
		return fmt.Errorf("rfb: unusable desktop size %dx%d", w, h)
	}
	c.W, c.H = w, h
	c.Pix = make([]byte, w*h*4)
	return nil
}

// SetEncodings tells the server what the client accepts, most wanted
// first. Quality is the Tight JPEG level 0-9, or -1 for no loss.
func (c *Client) SetEncodings(quality int, encs ...int32) error {
	if len(encs) == 0 {
		encs = []int32{EncTight, EncZRLE, EncRaw}
	}
	encs = append(encs, encCursorAlpha, encCursor, encDesktopSize, encPointerPos, encExtClipboard)
	if quality >= 0 && quality <= 9 {
		encs = append(encs, encQualityLow+int32(quality))
	}
	msg := make([]byte, 4, 4+len(encs)*4)
	msg[0] = msgSetEncodings
	binary.BigEndian.PutUint16(msg[2:], uint16(len(encs)))
	for _, e := range encs {
		msg = binary.BigEndian.AppendUint32(msg, uint32(e))
	}
	_, err := c.rw.Write(msg)
	return err
}

// Capture asks for the whole screen and returns the picture once all
// of it has arrived.
func (c *Client) Capture() (*image.RGBA, error) {
	if err := c.Request(false); err != nil {
		return nil, err
	}
	for got := 0; got < c.W*c.H; {
		info, err := c.ReadUpdate()
		if err != nil {
			return nil, err
		}
		if info.Resized {
			got = 0
			if err := c.Request(false); err != nil {
				return nil, err
			}
			continue
		}
		got += info.Area
	}
	return c.Image(), nil
}

// Request asks for an update: the changes when incremental, else the
// whole screen.
func (c *Client) Request(incremental bool) error {
	msg := make([]byte, 10)
	msg[0] = msgUpdateRequest
	msg[1] = boolByte(incremental)
	binary.BigEndian.PutUint16(msg[6:], uint16(c.W))
	binary.BigEndian.PutUint16(msg[8:], uint16(c.H))
	_, err := c.rw.Write(msg)
	return err
}

// Key sends a key press or release.
func (c *Client) Key(down bool, keysym uint32) error {
	msg := []byte{msgKeyEvent, boolByte(down), 0, 0, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(msg[4:], keysym)
	_, err := c.rw.Write(msg)
	return err
}

// Pointer sends the pointer position and button mask.
func (c *Client) Pointer(x, y int, buttons uint8) error {
	msg := []byte{msgPointerEvent, buttons, 0, 0, 0, 0}
	binary.BigEndian.PutUint16(msg[2:], uint16(x))
	binary.BigEndian.PutUint16(msg[4:], uint16(y))
	_, err := c.rw.Write(msg)
	return err
}

// SendClipboard hands text to the server through the extended
// clipboard, which carries UTF-8.
func (c *Client) SendClipboard(text string) error {
	return c.writeExtClip(clipProvide|clipText, packClipText(text))
}

func (c *Client) writeExtClip(flags uint32, payload []byte) error {
	msg := []byte{msgClientCutText, 0, 0, 0}
	msg = binary.BigEndian.AppendUint32(msg, uint32(-int32(4+len(payload))))
	msg = binary.BigEndian.AppendUint32(msg, flags)
	_, err := c.rw.Write(append(msg, payload...))
	return err
}

// Image returns a copy of the framebuffer.
func (c *Client) Image() *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, c.W, c.H))
	for i := 0; i+3 < len(c.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = c.Pix[i+2], c.Pix[i+1], c.Pix[i], 0xff
	}
	return img
}

func (c *Client) read(n int) ([]byte, error) {
	if n < 0 || n > 64<<20 {
		return nil, errors.New("rfb: message too large")
	}
	b := make([]byte, n)
	_, err := io.ReadFull(c.br, b)
	return b, err
}

// ReadUpdate handles server messages until one framebuffer update has
// been applied.
func (c *Client) ReadUpdate() (UpdateInfo, error) {
	var info UpdateInfo
	for {
		t, err := c.br.ReadByte()
		if err != nil {
			return info, err
		}
		switch t {
		case msgFramebufferUpdate:
			h, err := c.read(3)
			if err != nil {
				return info, err
			}
			n := int(binary.BigEndian.Uint16(h[1:]))
			for i := 0; i < n; i++ {
				last, err := c.rect(&info)
				if err != nil {
					return info, fmt.Errorf("rfb: rectangle %d: %w", i, err)
				}
				if last {
					break
				}
			}
			return info, nil
		case 1: // SetColourMapEntries; unused with a true-colour format
			h, err := c.read(5)
			if err != nil {
				return info, err
			}
			if _, err := c.read(int(binary.BigEndian.Uint16(h[3:])) * 6); err != nil {
				return info, err
			}
		case msgBell:
		case msgServerCutText:
			if err := c.cutText(); err != nil {
				return info, err
			}
		default:
			return info, fmt.Errorf("rfb: unknown server message %d", t)
		}
	}
}

func (c *Client) cutText() error {
	h, err := c.read(7)
	if err != nil {
		return err
	}
	l := int32(binary.BigEndian.Uint32(h[3:]))
	if l >= 0 {
		body, err := c.read(int(l))
		if err != nil {
			return err
		}
		c.Clipboard = latin1ToUTF8(body)
		return nil
	}
	body, err := c.read(int(-int64(l)))
	if err != nil || len(body) < 4 {
		return errors.New("rfb: bad extended clipboard message")
	}
	flags := binary.BigEndian.Uint32(body)
	switch {
	case flags&clipCaps != 0:
	case flags&clipNotify != 0 && flags&clipText != 0:
		return c.writeExtClip(clipRequest|clipText, nil)
	case flags&clipProvide != 0 && flags&clipText != 0:
		text, err := unpackClipText(body[4:])
		if err != nil {
			return err
		}
		c.Clipboard = text
	}
	return nil
}

func (c *Client) rect(info *UpdateInfo) (last bool, err error) {
	h, err := c.read(12)
	if err != nil {
		return false, err
	}
	r := Rect{
		X: int(binary.BigEndian.Uint16(h[0:])), Y: int(binary.BigEndian.Uint16(h[2:])),
		W: int(binary.BigEndian.Uint16(h[4:])), H: int(binary.BigEndian.Uint16(h[6:])),
	}
	enc := int32(binary.BigEndian.Uint32(h[8:]))
	info.Rects++
	switch enc {
	case encLastRect:
		return true, nil
	case encDesktopSize:
		info.Resized = true
		return false, c.resize(r.W, r.H)
	case encPointerPos:
		c.HostPointer = &[2]int{r.X, r.Y}
		return false, nil
	case encCursor:
		pix, err := c.read(r.W * r.H * 4)
		if err != nil {
			return false, err
		}
		rowBytes := (r.W + 7) / 8
		mask, err := c.read(rowBytes * r.H)
		if err != nil {
			return false, err
		}
		for i := 0; i < r.W*r.H; i++ {
			pix[i*4+3] = 0
			if mask[i/r.W*rowBytes+i%r.W/8]&(0x80>>(i%r.W%8)) != 0 {
				pix[i*4+3] = 0xff
			}
		}
		c.Cursor = &Cursor{W: r.W, H: r.H, HotX: r.X, HotY: r.Y, Pix: pix}
		return false, nil
	case encCursorAlpha:
		if _, err := c.read(4); err != nil {
			return false, err
		}
		pix, err := c.read(r.W * r.H * 4)
		if err != nil {
			return false, err
		}
		for i := 0; i+3 < len(pix); i += 4 {
			// Premultiplied RGBA on the wire, straight BGRA in memory.
			a := uint32(pix[i+3])
			rr, g, b := uint32(pix[i]), uint32(pix[i+1]), uint32(pix[i+2])
			if a > 0 && a < 255 {
				rr, g, b = min(255, rr*255/a), min(255, g*255/a), min(255, b*255/a)
			}
			pix[i], pix[i+1], pix[i+2] = byte(b), byte(g), byte(rr)
		}
		c.Cursor = &Cursor{W: r.W, H: r.H, HotX: r.X, HotY: r.Y, Pix: pix}
		return false, nil
	}
	if r.X+r.W > c.W || r.Y+r.H > c.H {
		return false, errors.New("rectangle outside the framebuffer")
	}
	info.Area += r.W * r.H
	switch enc {
	case EncRaw:
		for y := r.Y; y < r.Y+r.H; y++ {
			row := c.Pix[(y*c.W+r.X)*4 : (y*c.W+r.X+r.W)*4]
			if _, err := io.ReadFull(c.br, row); err != nil {
				return false, err
			}
		}
	case EncCopyRect:
		info.Copies++
		src, err := c.read(4)
		if err != nil {
			return false, err
		}
		sx, sy := int(binary.BigEndian.Uint16(src[0:])), int(binary.BigEndian.Uint16(src[2:]))
		if sx+r.W > c.W || sy+r.H > c.H {
			return false, errors.New("copy source outside the framebuffer")
		}
		tmp := make([]byte, r.W*r.H*4)
		for y := 0; y < r.H; y++ {
			copy(tmp[y*r.W*4:(y+1)*r.W*4], c.Pix[((sy+y)*c.W+sx)*4:])
		}
		for y := 0; y < r.H; y++ {
			copy(c.Pix[((r.Y+y)*c.W+r.X)*4:], tmp[y*r.W*4:(y+1)*r.W*4])
		}
	case EncZRLE:
		return false, c.zrleRect(r)
	case EncTight:
		return false, c.tightRect(r, info)
	default:
		return false, fmt.Errorf("unsupported encoding %d", enc)
	}
	return false, nil
}

func (c *Client) set(x, y int, b, g, r byte) {
	o := (y*c.W + x) * 4
	c.Pix[o], c.Pix[o+1], c.Pix[o+2], c.Pix[o+3] = b, g, r, 0xff
}

func readRun(r io.ByteReader) (int, error) {
	n := 1
	for {
		b, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		n += int(b)
		if b != 255 {
			return n, nil
		}
	}
}

func (c *Client) zrleRect(r Rect) error {
	h, err := c.read(4)
	if err != nil {
		return err
	}
	chunk, err := c.read(int(binary.BigEndian.Uint32(h)))
	if err != nil {
		return err
	}
	src, err := c.zrle.feed(chunk)
	if err != nil {
		return err
	}
	zr := bufio.NewReaderSize(src, 1)
	// A one-byte buffer is refused by bufio, which then allocates its
	// 16-byte minimum. Reads larger than that go straight through, so
	// at most 15 bytes could be read ahead; ZRLE data ends on a sync
	// flush, and the inflater never returns bytes past it.
	var px [3]byte
	pal := make([][3]byte, 0, 127)
	for ty := r.Y; ty < r.Y+r.H; ty += TileSize {
		for tx := r.X; tx < r.X+r.W; tx += TileSize {
			tw, th := min(TileSize, r.X+r.W-tx), min(TileSize, r.Y+r.H-ty)
			sub, err := zr.ReadByte()
			if err != nil {
				return err
			}
			switch {
			case sub == 0:
				buf := make([]byte, tw*th*3)
				if _, err := io.ReadFull(zr, buf); err != nil {
					return err
				}
				for i := 0; i < tw*th; i++ {
					c.set(tx+i%tw, ty+i/tw, buf[i*3], buf[i*3+1], buf[i*3+2])
				}
			case sub == 1:
				if _, err := io.ReadFull(zr, px[:]); err != nil {
					return err
				}
				for i := 0; i < tw*th; i++ {
					c.set(tx+i%tw, ty+i/tw, px[0], px[1], px[2])
				}
			case sub <= 16:
				pal = pal[:sub]
				for i := range pal {
					if _, err := io.ReadFull(zr, pal[i][:]); err != nil {
						return err
					}
				}
				bitsPer := 4
				if sub == 2 {
					bitsPer = 1
				} else if sub <= 4 {
					bitsPer = 2
				}
				rowBytes := (tw*bitsPer + 7) / 8
				data := make([]byte, rowBytes*th)
				if _, err := io.ReadFull(zr, data); err != nil {
					return err
				}
				for y := 0; y < th; y++ {
					for x := 0; x < tw; x++ {
						bit := x * bitsPer
						idx := int(data[y*rowBytes+bit/8]>>(8-bitsPer-bit%8)) & (1<<bitsPer - 1)
						if idx >= len(pal) {
							return errors.New("zrle palette index out of range")
						}
						c.set(tx+x, ty+y, pal[idx][0], pal[idx][1], pal[idx][2])
					}
				}
			case sub == 128:
				for i := 0; i < tw*th; {
					if _, err := io.ReadFull(zr, px[:]); err != nil {
						return err
					}
					n, err := readRun(zr)
					if err != nil {
						return err
					}
					if i+n > tw*th {
						return errors.New("zrle run past the tile")
					}
					for ; n > 0; n, i = n-1, i+1 {
						c.set(tx+i%tw, ty+i/tw, px[0], px[1], px[2])
					}
				}
			case sub >= 130:
				pal = pal[:sub-128]
				for i := range pal {
					if _, err := io.ReadFull(zr, pal[i][:]); err != nil {
						return err
					}
				}
				for i := 0; i < tw*th; {
					b, err := zr.ReadByte()
					if err != nil {
						return err
					}
					n := 1
					if b&0x80 != 0 {
						if n, err = readRun(zr); err != nil {
							return err
						}
					}
					idx := int(b & 0x7f)
					if idx >= len(pal) || i+n > tw*th {
						return errors.New("zrle palette run out of range")
					}
					for ; n > 0; n, i = n-1, i+1 {
						c.set(tx+i%tw, ty+i/tw, pal[idx][0], pal[idx][1], pal[idx][2])
					}
				}
			default:
				return fmt.Errorf("zrle subencoding %d is not defined", sub)
			}
		}
	}
	return nil
}

func (c *Client) compactLen() (int, error) {
	n := 0
	for i := 0; i < 3; i++ {
		b, err := c.br.ReadByte()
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

func (c *Client) tightRect(r Rect, info *UpdateInfo) error {
	ctl, err := c.br.ReadByte()
	if err != nil {
		return err
	}
	for i := 0; i < 4; i++ {
		if ctl>>i&1 != 0 {
			c.tight[i] = chunkInflater{}
		}
	}
	switch {
	case ctl&0xf0 == tightFill:
		px, err := c.read(3)
		if err != nil {
			return err
		}
		for y := r.Y; y < r.Y+r.H; y++ {
			for x := r.X; x < r.X+r.W; x++ {
				c.set(x, y, px[2], px[1], px[0])
			}
		}
		return nil
	case ctl&0xf0 == tightJPEG:
		n, err := c.compactLen()
		if err != nil {
			return err
		}
		data, err := c.read(n)
		if err != nil {
			return err
		}
		img, err := jpeg.Decode(bytes.NewReader(data))
		if err != nil {
			return err
		}
		if img.Bounds().Dx() != r.W || img.Bounds().Dy() != r.H {
			return errors.New("jpeg size does not match the rectangle")
		}
		rgba := image.NewRGBA(image.Rect(0, 0, r.W, r.H))
		draw.Draw(rgba, rgba.Bounds(), img, img.Bounds().Min, draw.Src)
		for y := 0; y < r.H; y++ {
			for x := 0; x < r.W; x++ {
				o := (y*r.W + x) * 4
				c.set(r.X+x, r.Y+y, rgba.Pix[o+2], rgba.Pix[o+1], rgba.Pix[o])
			}
		}
		info.JPEG++
		return nil
	case ctl&0x80 != 0:
		return fmt.Errorf("tight control byte %#x is not defined", ctl)
	}

	stream := int(ctl >> 4 & 3)
	filter := byte(0)
	if ctl&0x40 != 0 {
		if filter, err = c.br.ReadByte(); err != nil {
			return err
		}
	}
	var pal []byte
	rowBytes := r.W * 3
	switch filter {
	case 0, 2:
	case 1:
		nb, err := c.br.ReadByte()
		if err != nil {
			return err
		}
		if pal, err = c.read((int(nb) + 1) * 3); err != nil {
			return err
		}
		rowBytes = r.W
		if len(pal) == 6 {
			rowBytes = (r.W + 7) / 8
		}
	default:
		return fmt.Errorf("tight filter %d is not defined", filter)
	}
	size := rowBytes * r.H
	var data []byte
	if size < tightMinToZlib {
		if data, err = c.read(size); err != nil {
			return err
		}
	} else {
		n, err := c.compactLen()
		if err != nil {
			return err
		}
		chunk, err := c.read(n)
		if err != nil {
			return err
		}
		zr, err := c.tight[stream].feed(chunk)
		if err != nil {
			return err
		}
		data = make([]byte, size)
		if _, err := io.ReadFull(zr, data); err != nil {
			return err
		}
	}
	switch {
	case filter == 2:
		// Gradient: each sample is stored as the difference from
		// left + above - above-left, clamped to a byte.
		prev := make([]byte, r.W*3)
		cur := make([]byte, r.W*3)
		for y := 0; y < r.H; y++ {
			for x := 0; x < r.W; x++ {
				for k := 0; k < 3; k++ {
					pred := int(prev[x*3+k])
					if x > 0 {
						pred += int(cur[(x-1)*3+k]) - int(prev[(x-1)*3+k])
					}
					pred = max(0, min(255, pred))
					cur[x*3+k] = byte(pred + int(data[(y*r.W+x)*3+k]))
				}
				c.set(r.X+x, r.Y+y, cur[x*3+2], cur[x*3+1], cur[x*3])
			}
			prev, cur = cur, prev
		}
	case len(pal) == 6:
		for y := 0; y < r.H; y++ {
			for x := 0; x < r.W; x++ {
				i := int(data[y*rowBytes+x/8]>>(7-x%8)&1) * 3
				c.set(r.X+x, r.Y+y, pal[i+2], pal[i+1], pal[i])
			}
		}
	case pal != nil:
		for y := 0; y < r.H; y++ {
			for x := 0; x < r.W; x++ {
				i := int(data[y*r.W+x]) * 3
				if i+2 >= len(pal) {
					return errors.New("tight palette index out of range")
				}
				c.set(r.X+x, r.Y+y, pal[i+2], pal[i+1], pal[i])
			}
		}
	default:
		for y := 0; y < r.H; y++ {
			for x := 0; x < r.W; x++ {
				i := (y*r.W + x) * 3
				c.set(r.X+x, r.Y+y, data[i+2], data[i+1], data[i])
			}
		}
	}
	return nil
}
