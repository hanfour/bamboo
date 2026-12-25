// SPDX-License-Identifier: Apache-2.0

// Package rfb implements the server side of the Remote Framebuffer
// protocol (RFC 6143, version 3.8) plus the client half of its
// handshake.
//
// The server speaks to any standard VNC viewer and to the bamboo web
// viewer. Pixels enter the package as BGRX: four bytes per pixel in
// the order blue, green, red, unused. That is the layout an X server
// hands out for a 24-bit visual on a little-endian machine, so a
// capture needs no conversion before it is compared and encoded.
package rfb

import (
	"encoding/binary"
	"errors"
)

// Message types a client sends.
const (
	msgSetPixelFormat   = 0
	msgSetEncodings     = 2
	msgUpdateRequest    = 3
	msgKeyEvent         = 4
	msgPointerEvent     = 5
	msgClientCutText    = 6
	msgEnableContinuous = 150
	msgClientFence      = 248
)

// Message types a server sends.
const (
	msgFramebufferUpdate = 0
	msgBell              = 2
	msgServerCutText     = 3
)

// Encodings and pseudo-encodings.
const (
	EncRaw      int32 = 0
	EncCopyRect int32 = 1
	EncTight    int32 = 7
	EncZRLE     int32 = 16

	encCursor       int32 = -239
	encCursorAlpha  int32 = -314
	encDesktopSize  int32 = -223
	encLastRect     int32 = -224
	encPointerPos   int32 = -232
	encQualityLow   int32 = -32
	encQualityHigh  int32 = -23
	encCompressLow  int32 = -256
	encCompressHigh int32 = -247
	encExtClipboard int32 = -1063131698 // 0xC0A1E5CE
)

// Security types.
const (
	SecNone    byte = 1
	SecVNCAuth byte = 2
	SecARD     byte = 30
)

// PixelFormat is the wire description of a pixel.
type PixelFormat struct {
	BPP       uint8
	Depth     uint8
	BigEndian bool
	TrueColor bool
	RMax      uint16
	GMax      uint16
	BMax      uint16
	RShift    uint8
	GShift    uint8
	BShift    uint8
}

// NativeFormat is what the server offers: 32 bits per pixel,
// little-endian, red in bits 16-23. A BGRX buffer is already in this
// format.
var NativeFormat = PixelFormat{
	BPP: 32, Depth: 24, TrueColor: true,
	RMax: 255, GMax: 255, BMax: 255,
	RShift: 16, GShift: 8, BShift: 0,
}

func (p PixelFormat) marshal(b []byte) {
	b[0] = p.BPP
	b[1] = p.Depth
	b[2] = boolByte(p.BigEndian)
	b[3] = boolByte(p.TrueColor)
	binary.BigEndian.PutUint16(b[4:], p.RMax)
	binary.BigEndian.PutUint16(b[6:], p.GMax)
	binary.BigEndian.PutUint16(b[8:], p.BMax)
	b[10] = p.RShift
	b[11] = p.GShift
	b[12] = p.BShift
	b[13], b[14], b[15] = 0, 0, 0
}

func parsePixelFormat(b []byte) PixelFormat {
	return PixelFormat{
		BPP:       b[0],
		Depth:     b[1],
		BigEndian: b[2] != 0,
		TrueColor: b[3] != 0,
		RMax:      binary.BigEndian.Uint16(b[4:]),
		GMax:      binary.BigEndian.Uint16(b[6:]),
		BMax:      binary.BigEndian.Uint16(b[8:]),
		RShift:    b[10],
		GShift:    b[11],
		BShift:    b[12],
	}
}

func (p PixelFormat) valid() error {
	if p.BPP != 8 && p.BPP != 16 && p.BPP != 32 {
		return errors.New("rfb: unsupported bits per pixel")
	}
	if !p.TrueColor {
		return errors.New("rfb: colour-map pixel formats are not supported")
	}
	if p.RMax == 0 || p.GMax == 0 || p.BMax == 0 {
		return errors.New("rfb: zero colour maximum")
	}
	for _, ch := range [][2]uint32{
		{uint32(p.RMax), uint32(p.RShift)},
		{uint32(p.GMax), uint32(p.GShift)},
		{uint32(p.BMax), uint32(p.BShift)},
	} {
		if ch[1] >= uint32(p.BPP) || uint64(ch[0])<<ch[1] > uint64(1)<<p.BPP-1 {
			return errors.New("rfb: colour channel does not fit the pixel")
		}
	}
	return nil
}

func boolByte(v bool) byte {
	if v {
		return 1
	}
	return 0
}

// Rect is a rectangle on the framebuffer.
type Rect struct {
	X, Y, W, H int
}

// Empty reports whether r covers no pixels.
func (r Rect) Empty() bool { return r.W <= 0 || r.H <= 0 }

// Intersect returns the part of r inside o.
func (r Rect) Intersect(o Rect) Rect {
	x0, y0 := max(r.X, o.X), max(r.Y, o.Y)
	x1, y1 := min(r.X+r.W, o.X+o.W), min(r.Y+r.H, o.Y+o.H)
	if x1 <= x0 || y1 <= y0 {
		return Rect{}
	}
	return Rect{X: x0, Y: y0, W: x1 - x0, H: y1 - y0}
}

// Cursor is a pointer image. Pix is BGRA, four bytes per pixel, with
// straight (not premultiplied) alpha.
type Cursor struct {
	W, H       int
	HotX, HotY int
	Pix        []byte
}

// converter turns BGRX pixels into a client's pixel format.
type converter struct {
	pf     PixelFormat
	native bool
	bytes  int
	rt     [256]uint32
	gt     [256]uint32
	bt     [256]uint32
	// tight24 is set when Tight sends pixels as three bytes R, G, B.
	tight24 bool
	// cpixel is the ZRLE compact pixel size; cpixelOff is where the
	// compact bytes start inside a full pixel.
	cpixel    int
	cpixelOff int
}

func newConverter(pf PixelFormat) *converter {
	c := &converter{pf: pf, bytes: int(pf.BPP) / 8}
	c.native = pf == NativeFormat ||
		(pf.BPP == 32 && !pf.BigEndian && pf.TrueColor &&
			pf.RMax == 255 && pf.GMax == 255 && pf.BMax == 255 &&
			pf.RShift == 16 && pf.GShift == 8 && pf.BShift == 0)
	for i := 0; i < 256; i++ {
		c.rt[i] = (uint32(i) * uint32(pf.RMax) / 255) << pf.RShift
		c.gt[i] = (uint32(i) * uint32(pf.GMax) / 255) << pf.GShift
		c.bt[i] = (uint32(i) * uint32(pf.BMax) / 255) << pf.BShift
	}
	c.tight24 = pf.BPP == 32 && pf.Depth == 24 &&
		pf.RMax == 255 && pf.GMax == 255 && pf.BMax == 255
	c.cpixel = c.bytes
	if pf.BPP == 32 && pf.Depth <= 24 {
		mask := uint32(pf.RMax)<<pf.RShift | uint32(pf.GMax)<<pf.GShift | uint32(pf.BMax)<<pf.BShift
		switch {
		case mask&0xff000000 == 0:
			// Value sits in the low three bytes.
			c.cpixel = 3
			if pf.BigEndian {
				c.cpixelOff = 1
			}
		case mask&0x000000ff == 0:
			c.cpixel = 3
			if !pf.BigEndian {
				c.cpixelOff = 1
			}
		}
	}
	return c
}

// value returns the client pixel for one BGRX pixel given as
// 0x00RRGGBB.
func (c *converter) value(rgb uint32) uint32 {
	return c.rt[rgb>>16&0xff] | c.gt[rgb>>8&0xff] | c.bt[rgb&0xff]
}

// put writes one full pixel and returns the bytes written.
func (c *converter) put(dst []byte, rgb uint32) int {
	if c.native {
		dst[0] = byte(rgb)
		dst[1] = byte(rgb >> 8)
		dst[2] = byte(rgb >> 16)
		dst[3] = 0
		return 4
	}
	v := c.value(rgb)
	switch c.bytes {
	case 1:
		dst[0] = byte(v)
	case 2:
		if c.pf.BigEndian {
			dst[0], dst[1] = byte(v>>8), byte(v)
		} else {
			dst[0], dst[1] = byte(v), byte(v>>8)
		}
	default:
		if c.pf.BigEndian {
			binary.BigEndian.PutUint32(dst, v)
		} else {
			binary.LittleEndian.PutUint32(dst, v)
		}
	}
	return c.bytes
}

// putC writes a ZRLE compact pixel.
func (c *converter) putC(dst []byte, rgb uint32) int {
	if c.cpixel == c.bytes {
		return c.put(dst, rgb)
	}
	var full [4]byte
	c.put(full[:], rgb)
	copy(dst, full[c.cpixelOff:c.cpixelOff+3])
	return 3
}

// putT writes a Tight pixel.
func (c *converter) putT(dst []byte, rgb uint32) int {
	if c.tight24 {
		dst[0] = byte(rgb >> 16)
		dst[1] = byte(rgb >> 8)
		dst[2] = byte(rgb)
		return 3
	}
	return c.put(dst, rgb)
}

func (c *converter) tpixel() int {
	if c.tight24 {
		return 3
	}
	return c.bytes
}

// rgbAt reads the BGRX pixel at byte offset off as 0x00RRGGBB.
func rgbAt(pix []byte, off int) uint32 {
	return uint32(pix[off]) | uint32(pix[off+1])<<8 | uint32(pix[off+2])<<16
}
