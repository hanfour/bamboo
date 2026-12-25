// SPDX-License-Identifier: Apache-2.0

//go:build linux

package screen

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync"

	"golang.org/x/sys/unix"
)

// This file is a small Wayland client: the wire format and object
// bookkeeping, nothing protocol specific. A message is an object id,
// a 16-bit size and a 16-bit opcode, then 32-bit arguments; strings
// are length-prefixed and padded; file descriptors travel beside the
// bytes as SCM_RIGHTS.

const (
	// The first id is wl_display itself.
	wlDisplayID = 1
	// Ids from here up are chosen by the compositor.
	wlServerIDs = 0xff000000
	// The largest message the format allows.
	wlMaxMessage = 1 << 16
)

// wlHandler receives the events of one object. It runs on the read
// goroutine and must not block on the compositor.
type wlHandler func(opcode uint16, a *wlArgs)

// wlConn is a connection to a compositor.
type wlConn struct {
	sock *net.UnixConn

	// wmu orders writes and guards the id allocator.
	wmu    sync.Mutex
	nextID uint32
	free   []uint32

	// hmu guards the handlers.
	hmu      sync.Mutex
	handlers map[uint32]wlHandler

	// fds received and not yet claimed by an event.
	fds []int

	emu    sync.Mutex
	err    error
	closed chan struct{}
	once   sync.Once
}

func wlDial(path string) (*wlConn, error) {
	sock, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	c := &wlConn{
		sock:     sock,
		nextID:   2,
		handlers: map[uint32]wlHandler{},
		closed:   make(chan struct{}),
	}
	c.handlers[wlDisplayID] = c.displayEvent
	return c, nil
}

// fail records why the connection ended and closes it. The first
// reason is kept.
func (c *wlConn) fail(err error) {
	c.once.Do(func() {
		c.emu.Lock()
		c.err = err
		c.emu.Unlock()
		close(c.closed)
		_ = c.sock.Close()
	})
}

// Err returns why the connection ended, or nil while it is up.
func (c *wlConn) Err() error {
	c.emu.Lock()
	defer c.emu.Unlock()
	return c.err
}

func (c *wlConn) displayEvent(opcode uint16, a *wlArgs) {
	switch opcode {
	case 0: // error(object, code, message)
		obj, code, msg := a.uint(), a.uint(), a.str()
		c.fail(fmt.Errorf("wayland: protocol error %d on object %d: %s", code, obj, msg))
	case 1: // delete_id(id)
		id := a.uint()
		c.hmu.Lock()
		delete(c.handlers, id)
		c.hmu.Unlock()
		if id < wlServerIDs {
			c.wmu.Lock()
			c.free = append(c.free, id)
			c.wmu.Unlock()
		}
	}
}

// newID reserves an object id and routes its events to h, which may
// be nil for an object whose events are not needed.
func (c *wlConn) newID(h wlHandler) uint32 {
	c.wmu.Lock()
	var id uint32
	if n := len(c.free); n > 0 {
		id, c.free = c.free[n-1], c.free[:n-1]
	} else {
		id = c.nextID
		c.nextID++
	}
	c.wmu.Unlock()
	c.setHandler(id, h)
	return id
}

func (c *wlConn) setHandler(id uint32, h wlHandler) {
	c.hmu.Lock()
	if h == nil {
		delete(c.handlers, id)
	} else {
		c.handlers[id] = h
	}
	c.hmu.Unlock()
}

// wlMsg builds the arguments of a request.
type wlMsg struct {
	buf []byte
	fds []int
}

func (m *wlMsg) uint(v uint32) *wlMsg {
	m.buf = binary.LittleEndian.AppendUint32(m.buf, v)
	return m
}

func (m *wlMsg) int(v int32) *wlMsg { return m.uint(uint32(v)) } //nolint:gosec // G115: two's complement is the wire format

// fixed appends a whole number as 24.8 fixed point.
func (m *wlMsg) fixed(v int32) *wlMsg { return m.int(v * 256) }

func (m *wlMsg) str(s string) *wlMsg {
	m.uint(uint32(len(s) + 1)) //nolint:gosec // G115: strings here are short
	m.buf = append(m.buf, s...)
	m.buf = append(m.buf, 0)
	for len(m.buf)%4 != 0 {
		m.buf = append(m.buf, 0)
	}
	return m
}

func (m *wlMsg) fd(fd int) *wlMsg {
	m.fds = append(m.fds, fd)
	return m
}

// send writes one request. A nil m is a request without arguments.
// Errors end the connection and are reported by Err.
func (c *wlConn) send(obj uint32, opcode uint16, m *wlMsg) {
	var body []byte
	var fds []int
	if m != nil {
		body, fds = m.buf, m.fds
	}
	size := 8 + len(body)
	if size >= wlMaxMessage {
		c.fail(errors.New("wayland: request too large"))
		return
	}
	out := make([]byte, 8, size)
	binary.LittleEndian.PutUint32(out, obj)
	binary.LittleEndian.PutUint32(out[4:], uint32(size)<<16|uint32(opcode)) //nolint:gosec // G115: size is below 1<<16
	out = append(out, body...)
	var oob []byte
	if len(fds) > 0 {
		oob = unix.UnixRights(fds...)
	}
	c.wmu.Lock()
	_, _, err := c.sock.WriteMsgUnix(out, oob, nil)
	c.wmu.Unlock()
	if err != nil {
		c.fail(fmt.Errorf("wayland: write: %w", err))
	}
}

// wlArgs reads the arguments of an event.
type wlArgs struct {
	c   *wlConn
	buf []byte
	bad bool
}

func (a *wlArgs) uint() uint32 {
	if len(a.buf) < 4 {
		a.bad = true
		return 0
	}
	v := binary.LittleEndian.Uint32(a.buf)
	a.buf = a.buf[4:]
	return v
}

func (a *wlArgs) int() int32 { return int32(a.uint()) } //nolint:gosec // G115: two's complement is the wire format

func (a *wlArgs) str() string {
	n := int(a.uint())
	padded := (n + 3) &^ 3
	if n == 0 || len(a.buf) < padded {
		a.bad = a.bad || n != 0
		return ""
	}
	s := string(a.buf[:n-1])
	a.buf = a.buf[padded:]
	return s
}

// fd takes the next received descriptor, or -1.
func (a *wlArgs) fd() int {
	if len(a.c.fds) == 0 {
		a.bad = true
		return -1
	}
	fd := a.c.fds[0]
	a.c.fds = a.c.fds[1:]
	return fd
}

// read dispatches events until the connection ends.
func (c *wlConn) read() {
	store := make([]byte, 0, 2*wlMaxMessage)
	buf := store
	chunk := make([]byte, wlMaxMessage)
	oob := make([]byte, unix.CmsgSpace(4*28))
	for {
		n, oobn, _, _, err := c.sock.ReadMsgUnix(chunk, oob)
		if n == 0 && err == nil {
			err = errors.New("the compositor closed the connection")
		}
		if err != nil {
			c.fail(fmt.Errorf("wayland: read: %w", err))
			return
		}
		if oobn > 0 {
			msgs, _ := unix.ParseSocketControlMessage(oob[:oobn])
			for i := range msgs {
				got, _ := unix.ParseUnixRights(&msgs[i])
				for _, fd := range got {
					unix.CloseOnExec(fd)
				}
				c.fds = append(c.fds, got...)
			}
		}
		buf = append(buf, chunk[:n]...)
		for len(buf) >= 8 {
			obj := binary.LittleEndian.Uint32(buf)
			word := binary.LittleEndian.Uint32(buf[4:])
			size, opcode := int(word>>16), uint16(word&0xffff) //nolint:gosec // G115: masked to 16 bits
			if size < 8 {
				c.fail(errors.New("wayland: malformed event"))
				return
			}
			if len(buf) < size {
				break
			}
			c.hmu.Lock()
			h := c.handlers[obj]
			c.hmu.Unlock()
			if h != nil {
				h(opcode, &wlArgs{c: c, buf: buf[8:size]})
			}
			buf = buf[size:]
		}
		// Move what is left of a split event to the front.
		store = append(store[:0], buf...)
		buf = store
	}
}

// sync asks the compositor to answer once it has handled everything
// sent so far; done is closed when it has.
func (c *wlConn) sync() <-chan struct{} {
	done := make(chan struct{})
	id := c.newID(nil)
	c.setHandler(id, func(uint16, *wlArgs) {
		c.setHandler(id, nil)
		close(done)
	})
	c.send(wlDisplayID, 0, new(wlMsg).uint(id))
	return done
}

// roundTrip waits until the compositor has handled everything sent
// so far, so the events it caused have been dispatched.
func (c *wlConn) roundTrip() error {
	select {
	case <-c.sync():
		return nil
	case <-c.closed:
		return c.Err()
	}
}

// bind creates a client object for the global called name.
func (c *wlConn) bind(registry, name uint32, iface string, version uint32, h wlHandler) uint32 {
	id := c.newID(h)
	c.send(registry, 0, new(wlMsg).uint(name).str(iface).uint(version).uint(id))
	return id
}
