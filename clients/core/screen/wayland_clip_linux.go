// SPDX-License-Identifier: Apache-2.0

//go:build linux

package screen

import (
	"io"
	"os"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// The clipboard goes through the data control protocol, which lets a
// client without a window read and replace the selection. The wlroots
// protocol (zwlr_data_control_manager_v1) and the later standard one
// (ext_data_control_manager_v1) have the same requests and events.

const (
	// Larger clipboard contents are not shared, as on X11.
	wlMaxClipboard = maxX11Clipboard
	// A program that does not read or write its end of the pipe is
	// given up on after this long.
	wlClipTimeout = 5 * time.Second
)

// Text types, in the order they are asked for.
var wlTextTypes = []string{"text/plain;charset=utf-8", "UTF8_STRING", "text/plain", "STRING", "TEXT"}

type wlClip struct {
	c      *wlConn
	device uint32
	mgr    uint32
	ch     chan string

	// offers holds the types of each offer announced and not yet
	// replaced. It is used on the read goroutine only.
	offers map[uint32][]string

	// mu guards source, our own live selection, or 0.
	mu     sync.Mutex
	source uint32
}

func newWLClip(c *wlConn, mgr, seat uint32) *wlClip {
	cl := &wlClip{c: c, mgr: mgr, ch: make(chan string, 4), offers: map[uint32][]string{}}
	cl.device = c.newID(cl.deviceEvent)
	// get_data_device(id, seat)
	c.send(mgr, 1, new(wlMsg).uint(cl.device).uint(seat))
	return cl
}

func (cl *wlClip) deviceEvent(opcode uint16, a *wlArgs) {
	switch opcode {
	case 0: // data_offer(id): a new object, its types follow
		id := a.uint()
		cl.offers[id] = nil
		cl.c.setHandler(id, func(op uint16, a *wlArgs) {
			if op == 0 { // offer(mime_type)
				cl.offers[id] = append(cl.offers[id], a.str())
			}
		})
	case 1: // selection(id): the clipboard changed
		id := a.uint()
		types := cl.offers[id]
		cl.mu.Lock()
		own := cl.source != 0
		cl.mu.Unlock()
		if id != 0 && !own {
			cl.receive(id, types)
		}
		// This offer, and any that never became the selection, are
		// done with.
		for old := range cl.offers {
			cl.c.send(old, 1, nil) // destroy
			cl.c.setHandler(old, nil)
			delete(cl.offers, old)
		}
	}
}

// receive asks the owner of the selection to write it into a pipe
// and reads the text on a goroutine of its own.
func (cl *wlClip) receive(offer uint32, types []string) {
	mime := ""
	for _, want := range wlTextTypes {
		for _, have := range types {
			if have == want && mime == "" {
				mime = want
			}
		}
	}
	if mime == "" {
		return
	}
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
		return
	}
	// receive(mime_type, fd)
	cl.c.send(offer, 0, new(wlMsg).str(mime).fd(p[1]))
	_ = unix.Close(p[1])
	// A non-blocking descriptor lets the read have a deadline.
	_ = unix.SetNonblock(p[0], true)
	f := os.NewFile(uintptr(p[0]), "clipboard") //nolint:gosec // G115: a descriptor
	go func() {
		defer func() { _ = f.Close() }()
		_ = f.SetReadDeadline(time.Now().Add(wlClipTimeout))
		data, err := io.ReadAll(io.LimitReader(f, wlMaxClipboard+1))
		if err != nil || len(data) > wlMaxClipboard {
			return
		}
		select {
		case cl.ch <- string(data):
		default:
		}
	}()
}

// set makes text the selection.
func (cl *wlClip) set(text string) {
	if len(text) > wlMaxClipboard {
		return
	}
	id := cl.c.newID(nil)
	cl.c.setHandler(id, func(opcode uint16, a *wlArgs) {
		switch opcode {
		case 0: // send(mime_type, fd): a program pastes
			_ = a.str()
			fd := a.fd()
			if fd < 0 {
				return
			}
			_ = unix.SetNonblock(fd, true)
			f := os.NewFile(uintptr(fd), "clipboard") //nolint:gosec // G115: a descriptor
			go func() {
				_ = f.SetWriteDeadline(time.Now().Add(wlClipTimeout))
				_, _ = io.WriteString(f, text)
				_ = f.Close()
			}()
		case 1: // cancelled: another selection replaced this one
			cl.c.send(id, 1, nil) // destroy
			cl.c.setHandler(id, nil)
			cl.mu.Lock()
			if cl.source == id {
				cl.source = 0
			}
			cl.mu.Unlock()
		}
	})
	cl.mu.Lock()
	defer cl.mu.Unlock()
	// create_data_source(id)
	cl.c.send(cl.mgr, 0, new(wlMsg).uint(id))
	for _, t := range wlTextTypes {
		cl.c.send(id, 0, new(wlMsg).str(t)) // offer(mime_type)
	}
	// set_selection(source). The previous source, if any, is told
	// it was cancelled and destroys itself.
	cl.c.send(cl.device, 0, new(wlMsg).uint(id))
	cl.source = id
}
