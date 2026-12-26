// SPDX-License-Identifier: Apache-2.0

package rfb

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/klauspost/compress/zlib"
)

const (
	maxCredits  = 4
	maxCutText  = 4 << 20
	maxEncCount = 1024
	maxNameLen  = 255
)

// ErrResize is returned by WriteUpdate when the desktop changed size
// and the viewer cannot follow. The caller should close the
// connection; the viewer sees the new size when it reconnects.
var ErrResize = errors.New("rfb: viewer does not support desktop resize")

// Config describes a server session.
type Config struct {
	// Name is the desktop name shown by the viewer.
	Name string
	// Password, when set, is required from the viewer.
	Password string
	// ViewOnly drops key, pointer and clipboard input.
	ViewOnly bool
	// Workers bounds parallel JPEG compression. Zero means one per
	// CPU.
	Workers int
}

// Handler receives viewer input. Calls come from the goroutine that
// runs Serve, in the order the viewer sent them.
type Handler interface {
	Key(down bool, keysym uint32)
	Pointer(x, y int, buttons uint8)
	CutText(text string)
}

// Conn is one viewer.
type Conn struct {
	rw  io.ReadWriter
	br  *bufio.Reader
	cfg Config

	// wmu serialises writes and guards the encoder.
	wmu sync.Mutex
	enc *encoder
	out []byte

	mu        sync.Mutex
	pf        PixelFormat
	pfDirty   bool
	caps      caps
	credits   int
	full      bool
	w, h      int
	clip      string
	clipKnown bool

	ready chan struct{}
}

// caps is what the viewer listed in SetEncodings.
type caps struct {
	preferred   int32
	cursor      bool
	cursorAlpha bool
	desktopSize bool
	pointerPos  bool
	extClip     bool
	copyRect    bool
	quality     int // 0-9, or -1 when the viewer wants no loss
}

// jpegQuality maps Tight quality levels to JPEG quality.
var jpegQuality = [10]int{20, 30, 40, 50, 60, 70, 76, 82, 88, 94}

// Accept runs the handshake as a server for a w x h desktop and
// returns the session.
func Accept(rw io.ReadWriter, cfg Config, w, h int) (*Conn, error) {
	if err := ServerHandshake(rw, cfg.Password); err != nil {
		return nil, err
	}
	c := &Conn{
		rw:    rw,
		br:    bufio.NewReaderSize(rw, 4096),
		cfg:   cfg,
		pf:    NativeFormat,
		w:     w,
		h:     h,
		ready: make(chan struct{}, 1),
		caps:  caps{preferred: EncRaw, quality: -1},
	}
	c.enc = newEncoder(NativeFormat, cfg.Workers)
	var shared [1]byte
	if _, err := io.ReadFull(c.br, shared[:]); err != nil {
		return nil, err
	}
	name := cfg.Name
	if len(name) > maxNameLen {
		name = name[:maxNameLen]
	}
	init := make([]byte, 24, 24+len(name))
	binary.BigEndian.PutUint16(init[0:], uint16(w))
	binary.BigEndian.PutUint16(init[2:], uint16(h))
	NativeFormat.marshal(init[4:20])
	binary.BigEndian.PutUint32(init[20:], uint32(len(name)))
	if _, err := rw.Write(append(init, name...)); err != nil {
		return nil, err
	}
	return c, nil
}

// Ready is signalled when the viewer asks for an update.
func (c *Conn) Ready() <-chan struct{} { return c.ready }

// Take consumes one update request. full is true when the viewer
// asked for the whole screen rather than the changes.
func (c *Conn) Take() (ok, full bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.credits == 0 {
		return false, false
	}
	c.credits--
	full = c.full
	c.full = false
	return true, full
}

// Peek reports whether an update request is waiting, and whether it
// asks for the whole screen, without consuming it.
func (c *Conn) Peek() (pending, full bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.credits > 0, c.credits > 0 && c.full
}

// Lossy reports whether the viewer accepts JPEG.
func (c *Conn) Lossy() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.caps.preferred == EncTight && c.caps.quality >= 0
}

// QualityLevel returns the viewer's Tight quality level, 0 to 9, or -1.
func (c *Conn) QualityLevel() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.caps.quality
}

// CopyRect reports whether the viewer can move pixels it already has.
func (c *Conn) CopyRect() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.caps.copyRect
}

// Copy tells the viewer to move pixels it already shows: the area of
// Dst's size at SrcX, SrcY moves to Dst.
type Copy struct {
	Dst        Rect
	SrcX, SrcY int
}

// Update is one framebuffer update.
type Update struct {
	Frame Frame
	// Copy, when set, is applied by the viewer before Dirty is
	// drawn. Dirty must hold whatever the copy leaves wrong.
	Copy *Copy
	// Dirty are the tiles to send. It may be nil.
	Dirty *TileSet
	// Lossless sends photo tiles without JPEG.
	Lossless bool
	// Cursor, when set, replaces the viewer's pointer image.
	Cursor *Cursor
	// Resized announces Frame.W x Frame.H as the new desktop size.
	Resized bool
	// Pointer, when set, tells the viewer where the host's pointer is.
	Pointer *[2]int
	// Encoded, when set, is called once Frame is no longer read:
	// after encoding and before the bytes go to the network.
	Encoded func()
}

// WriteUpdate encodes and sends u. Only one goroutine may call it at
// a time.
func (c *Conn) WriteUpdate(u Update) (EncodeStats, error) {
	c.mu.Lock()
	caps := c.caps
	if c.pfDirty {
		c.pfDirty = false
		pf := c.pf
		c.mu.Unlock()
		c.wmu.Lock()
		c.enc.setFormat(pf)
		c.wmu.Unlock()
	} else {
		c.mu.Unlock()
	}

	released := false
	release := func() {
		if !released && u.Encoded != nil {
			u.Encoded()
		}
		released = true
	}
	defer release()

	c.wmu.Lock()
	defer c.wmu.Unlock()
	out := append(c.out[:0], msgFramebufferUpdate, 0, 0, 0)
	rects := 0
	var st EncodeStats

	if u.Resized {
		if !caps.desktopSize {
			return st, ErrResize
		}
		c.mu.Lock()
		c.w, c.h = u.Frame.W, u.Frame.H
		c.mu.Unlock()
		out = appendRectHeader(out, Rect{W: u.Frame.W, H: u.Frame.H}, encDesktopSize)
		rects++
		// The viewer reallocates its buffer here. The content
		// follows in the next update.
		u.Dirty = nil
	}
	if u.Cursor != nil && (caps.cursor || caps.cursorAlpha) {
		out = c.enc.appendCursor(out, u.Cursor, caps.cursorAlpha)
		rects++
	}
	if u.Pointer != nil && caps.pointerPos {
		out = appendRectHeader(out, Rect{X: u.Pointer[0], Y: u.Pointer[1]}, encPointerPos)
		rects++
	}
	if u.Copy != nil && !u.Resized {
		if caps.copyRect {
			out = appendRectHeader(out, u.Copy.Dst, EncCopyRect)
			out = binary.BigEndian.AppendUint16(out, uint16(u.Copy.SrcX))
			out = binary.BigEndian.AppendUint16(out, uint16(u.Copy.SrcY))
			rects++
		} else {
			// The viewer withdrew the encoding after the copy was
			// planned. Dirty assumed the copy, so send everything.
			u.Dirty = NewTileSet(u.Frame.W, u.Frame.H)
			u.Dirty.SetAll()
		}
	}
	if u.Dirty != nil && !u.Dirty.Empty() {
		var n int
		switch caps.preferred {
		case EncTight:
			opt := tightOptions{}
			if caps.quality >= 0 && !u.Lossless {
				opt.jpegQuality = jpegQuality[caps.quality]
			}
			out, st = c.enc.encodeTight(out, u.Frame, u.Dirty, opt)
			n = st.Rects
		case EncZRLE:
			out, n = c.enc.encodeZRLE(out, u.Frame, u.Dirty)
		default:
			out, n = c.enc.encodeRaw(out, u.Frame, u.Dirty)
		}
		rects += n
	}
	if rects > 0xffff {
		return st, errors.New("rfb: too many rectangles in one update")
	}
	binary.BigEndian.PutUint16(out[2:], uint16(rects))
	st.Rects = rects
	st.Bytes = len(out)
	release()
	_, err := c.rw.Write(out)
	if cap(out) <= 4<<20 {
		c.out = out
	} else {
		c.out = nil
	}
	return st, err
}

// SetClipboard offers text to the viewer.
func (c *Conn) SetClipboard(text string) error {
	c.mu.Lock()
	if c.clipKnown && c.clip == text {
		c.mu.Unlock()
		return nil
	}
	c.clip, c.clipKnown = text, true
	ext := c.caps.extClip
	c.mu.Unlock()
	if ext {
		// Announce only; the viewer asks for the text when it wants it.
		return c.writeExtClip(clipNotify|clipText, nil)
	}
	return c.writeCutText(utf8ToLatin1(text))
}

func (c *Conn) writeCutText(data []byte) error {
	msg := make([]byte, 8, 8+len(data))
	msg[0] = msgServerCutText
	binary.BigEndian.PutUint32(msg[4:], uint32(len(data)))
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err := c.rw.Write(append(msg, data...))
	return err
}

// Serve reads viewer messages until the connection ends.
func (c *Conn) Serve(h Handler) error {
	var b [20]byte
	for {
		t, err := c.br.ReadByte()
		if err != nil {
			return err
		}
		switch t {
		case msgSetPixelFormat:
			if _, err := io.ReadFull(c.br, b[:19]); err != nil {
				return err
			}
			pf := parsePixelFormat(b[3:19])
			if err := pf.valid(); err != nil {
				return err
			}
			c.mu.Lock()
			c.pf, c.pfDirty = pf, true
			c.mu.Unlock()
		case msgSetEncodings:
			if _, err := io.ReadFull(c.br, b[:3]); err != nil {
				return err
			}
			n := int(binary.BigEndian.Uint16(b[1:]))
			if n > maxEncCount {
				return errors.New("rfb: too many encodings")
			}
			buf := make([]byte, n*4)
			if _, err := io.ReadFull(c.br, buf); err != nil {
				return err
			}
			if err := c.setEncodings(buf); err != nil {
				return err
			}
		case msgUpdateRequest:
			if _, err := io.ReadFull(c.br, b[:9]); err != nil {
				return err
			}
			c.mu.Lock()
			if c.credits < maxCredits {
				c.credits++
			}
			if b[0] == 0 {
				c.full = true
			}
			c.mu.Unlock()
			select {
			case c.ready <- struct{}{}:
			default:
			}
		case msgKeyEvent:
			if _, err := io.ReadFull(c.br, b[:7]); err != nil {
				return err
			}
			if !c.cfg.ViewOnly {
				h.Key(b[0] != 0, binary.BigEndian.Uint32(b[3:]))
			}
		case msgPointerEvent:
			if _, err := io.ReadFull(c.br, b[:5]); err != nil {
				return err
			}
			if !c.cfg.ViewOnly {
				h.Pointer(int(binary.BigEndian.Uint16(b[1:])), int(binary.BigEndian.Uint16(b[3:])), b[0])
			}
		case msgClientCutText:
			if _, err := io.ReadFull(c.br, b[:7]); err != nil {
				return err
			}
			if err := c.readCutText(int32(binary.BigEndian.Uint32(b[3:])), h); err != nil {
				return err
			}
		default:
			return fmt.Errorf("rfb: unknown message type %d", t)
		}
	}
}

func (c *Conn) setEncodings(buf []byte) error {
	next := caps{preferred: EncRaw, quality: -1}
	picked := false
	for i := 0; i+4 <= len(buf); i += 4 {
		e := int32(binary.BigEndian.Uint32(buf[i:]))
		switch {
		case e == EncTight || e == EncZRLE || e == EncRaw:
			if !picked {
				next.preferred, picked = e, true
			}
		case e == EncCopyRect:
			next.copyRect = true
		case e == encCursor:
			next.cursor = true
		case e == encCursorAlpha:
			next.cursorAlpha = true
		case e == encDesktopSize:
			next.desktopSize = true
		case e == encPointerPos:
			next.pointerPos = true
		case e == encExtClipboard:
			next.extClip = true
		case e >= encQualityLow && e <= encQualityHigh:
			next.quality = int(e - encQualityLow)
		}
	}
	c.mu.Lock()
	hadExt := c.caps.extClip
	c.caps = next
	c.mu.Unlock()
	if next.extClip && !hadExt {
		// Text only, and no unsolicited transfers: each side asks.
		var size [4]byte
		return c.writeExtClip(clipCaps|clipText|clipRequest|clipNotify|clipProvide, size[:])
	}
	return nil
}

// Extended clipboard flags.
const (
	clipText    uint32 = 1 << 0
	clipCaps    uint32 = 1 << 24
	clipRequest uint32 = 1 << 25
	clipPeek    uint32 = 1 << 26
	clipNotify  uint32 = 1 << 27
	clipProvide uint32 = 1 << 28
)

func (c *Conn) writeExtClip(flags uint32, payload []byte) error {
	msg := make([]byte, 12, 12+len(payload))
	msg[0] = msgServerCutText
	binary.BigEndian.PutUint32(msg[4:], uint32(-int32(4+len(payload))))
	binary.BigEndian.PutUint32(msg[8:], flags)
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err := c.rw.Write(append(msg, payload...))
	return err
}

func (c *Conn) readCutText(length int32, h Handler) error {
	if length >= 0 {
		if length > maxCutText {
			return errors.New("rfb: clipboard text too large")
		}
		buf := make([]byte, length)
		if _, err := io.ReadFull(c.br, buf); err != nil {
			return err
		}
		if !c.cfg.ViewOnly {
			h.CutText(latin1ToUTF8(buf))
		}
		return nil
	}
	n := -int64(length)
	if n < 4 || n > maxCutText {
		return errors.New("rfb: bad extended clipboard message")
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(c.br, buf); err != nil {
		return err
	}
	flags := binary.BigEndian.Uint32(buf)
	body := buf[4:]
	switch {
	case flags&clipCaps != 0:
		return nil
	case flags&clipRequest != 0:
		if flags&clipText == 0 {
			return nil
		}
		c.mu.Lock()
		text := c.clip
		c.mu.Unlock()
		return c.writeExtClip(clipProvide|clipText, packClipText(text))
	case flags&clipPeek != 0:
		c.mu.Lock()
		known := c.clipKnown
		c.mu.Unlock()
		f := clipNotify
		if known {
			f |= clipText
		}
		return c.writeExtClip(f, nil)
	case flags&clipNotify != 0:
		if flags&clipText == 0 || c.cfg.ViewOnly {
			return nil
		}
		return c.writeExtClip(clipRequest|clipText, nil)
	case flags&clipProvide != 0:
		if flags&clipText == 0 || c.cfg.ViewOnly {
			return nil
		}
		text, err := unpackClipText(body)
		if err != nil {
			return err
		}
		h.CutText(text)
	}
	return nil
}

func packClipText(text string) []byte {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\n", "\r\n")
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(text)+1))
	_, _ = zw.Write(n[:])
	_, _ = zw.Write([]byte(text))
	_, _ = zw.Write([]byte{0})
	_ = zw.Close()
	return buf.Bytes()
}

func unpackClipText(body []byte) (string, error) {
	zr, err := zlib.NewReader(bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	var n [4]byte
	if _, err := io.ReadFull(zr, n[:]); err != nil {
		return "", err
	}
	l := binary.BigEndian.Uint32(n[:])
	if l > maxCutText {
		return "", errors.New("rfb: clipboard text too large")
	}
	text := make([]byte, l)
	if _, err := io.ReadFull(zr, text); err != nil {
		return "", err
	}
	text = bytes.TrimRight(text, "\x00")
	return strings.ReplaceAll(string(text), "\r\n", "\n"), nil
}

func latin1ToUTF8(b []byte) string {
	r := make([]rune, len(b))
	for i, c := range b {
		r[i] = rune(c)
	}
	return string(r)
}

func utf8ToLatin1(s string) []byte {
	out := make([]byte, 0, len(s))
	for _, r := range s {
		if r > 0xff {
			r = '?'
		}
		out = append(out, byte(r))
	}
	return out
}
