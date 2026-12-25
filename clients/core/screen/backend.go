// SPDX-License-Identifier: Apache-2.0

// Package screen shares a desktop with other mesh devices.
//
// A Host captures one display through a Backend and serves it to any
// number of viewers over RFB, so a stock VNC client works as well as
// the bundled web viewer. A Gateway serves that web viewer and
// bridges its WebSocket to RFB.
//
// The network gate is the caller's: Host.ServeConn expects a
// connection that was already checked against the mesh peer list.
package screen

import (
	"errors"

	"github.com/hanfour/bamboo/clients/core/rfb"
)

// ErrNoDisplay is returned when no display can be captured on this
// device.
var ErrNoDisplay = errors.New("screen: no display to share")

// Changes is what happened on the display since the previous Poll.
type Changes struct {
	// Damage lists areas that may have changed.
	Damage []rfb.Rect
	// Resized reports a new desktop size; Size returns it.
	Resized bool
	// Cursor reports a new pointer image.
	Cursor bool
}

// Backend is one display: capture, input and clipboard.
//
// Poll and Grab are called from a single goroutine. The input methods
// are called from viewer goroutines and must be safe to call
// concurrently with everything else.
type Backend interface {
	// Size returns the desktop size in pixels.
	Size() (w, h int)
	// Notify is signalled when Poll has something to report. It may
	// be signalled spuriously.
	Notify() <-chan struct{}
	// Poll returns and clears the pending changes.
	Poll() Changes
	// Grab captures r as BGRX. The returned slice is valid until the
	// next Grab.
	Grab(r rfb.Rect) (pix []byte, stride int, err error)
	// Cursor returns the current pointer image, or nil when the
	// backend cannot read it.
	Cursor() *rfb.Cursor
	// PointerPos returns where the pointer is.
	PointerPos() (x, y int, ok bool)

	// Key presses or releases an X11 keysym.
	Key(down bool, keysym uint32)
	// Pointer moves the pointer and sets the button mask. Bits 0-2
	// are left, middle and right; bits 3-6 are the wheel.
	Pointer(x, y int, buttons uint8)
	// SetClipboard replaces the display's clipboard text.
	SetClipboard(text string)
	// Clipboard delivers the clipboard text when it changes on the
	// display. It may be nil.
	Clipboard() <-chan string

	Close() error
}

// ErrRetry is returned by Grab when the capture could not be made
// right now, for example because the display is changing size. The
// host skips the frame.
var ErrRetry = errors.New("screen: capture not available right now")

// SessionOwner is implemented by a Backend that knows which user the
// desktop belongs to. Files sent to the screen are given to that
// user.
type SessionOwner interface {
	Owner() (uid, gid int, ok bool)
}

// Lifetime is implemented by a Backend that learns when its display
// goes away: the session ends, the server exits. The host stops then,
// also while nobody is watching, so the caller can look for a display
// again and stop saying that a screen is shared.
type Lifetime interface {
	// Gone is closed when the display can no longer be used.
	Gone() <-chan struct{}
}

// ErrDisplayGone is returned by Host.Run when the display went away.
var ErrDisplayGone = errors.New("screen: the display went away")
