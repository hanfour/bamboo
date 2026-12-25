// SPDX-License-Identifier: Apache-2.0

package screen

import (
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/hanfour/bamboo/clients/core/rfb"
)

// Monitor is one screen of a desktop that spans several.
type Monitor struct {
	Name    string
	Rect    rfb.Rect
	Primary bool
}

// MonitorLister is implemented by a Backend that can tell the screens
// of its desktop apart.
type MonitorLister interface {
	Monitors() ([]Monitor, error)
}

// MonitorPicker is implemented by a Backend whose display captures
// each monitor on its own, and so opens one monitor instead of
// cutting it out of a picture of them all.
type MonitorPicker interface {
	PickMonitor(which string) (Backend, error)
}

// OneMonitor returns a Backend that shows a single monitor of b. The
// monitor is named by its position in the list, counting from 1, by
// its name, or as "primary". When the monitor goes away the whole
// desktop is shown until it comes back.
//
// OneMonitor takes over b: on success the returned Backend is the one
// to use and to close.
func OneMonitor(b Backend, which string) (Backend, error) {
	if p, ok := b.(MonitorPicker); ok {
		one, err := p.PickMonitor(which)
		if err != nil {
			return nil, err
		}
		_ = b.Close()
		return one, nil
	}
	l, ok := b.(MonitorLister)
	if !ok {
		return nil, fmt.Errorf("screen: this display cannot tell its monitors apart")
	}
	m := &oneMonitor{Backend: b, lister: l, which: which}
	if !m.locate() {
		list, _ := l.Monitors()
		names := make([]string, len(list))
		for i, mon := range list {
			names[i] = fmt.Sprintf("%d (%s)", i+1, mon.Name)
		}
		return nil, fmt.Errorf("screen: no monitor %q; this desktop has: %s", which, strings.Join(names, ", "))
	}
	return m, nil
}

type oneMonitor struct {
	Backend
	lister MonitorLister
	which  string

	mu   sync.Mutex
	rect rfb.Rect
}

// locate finds the monitor again and reports whether it is there.
// Without it the whole desktop is taken.
func (m *oneMonitor) locate() bool {
	w, h := m.Backend.Size()
	rect, found := rfb.Rect{W: w, H: h}, false
	if list, err := m.lister.Monitors(); err == nil {
		n, _ := strconv.Atoi(m.which)
		for i, mon := range list {
			if i+1 == n || mon.Name == m.which || (m.which == "primary" && mon.Primary) {
				if r := mon.Rect.Intersect(rect); !r.Empty() {
					rect, found = r, true
				}
				break
			}
		}
	}
	m.mu.Lock()
	m.rect = rect
	m.mu.Unlock()
	return found
}

func (m *oneMonitor) area() rfb.Rect {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rect
}

func (m *oneMonitor) Size() (w, h int) {
	r := m.area()
	return r.W, r.H
}

func (m *oneMonitor) Poll() Changes {
	ch := m.Backend.Poll()
	if ch.Resized {
		// The layout changed. Whatever the monitor is now, the
		// picture starts over.
		m.locate()
		return Changes{Resized: true, Cursor: ch.Cursor}
	}
	area := m.area()
	out := ch.Damage[:0]
	for _, r := range ch.Damage {
		if r = r.Intersect(area); !r.Empty() {
			r.X, r.Y = r.X-area.X, r.Y-area.Y
			out = append(out, r)
		}
	}
	ch.Damage = out
	return ch
}

func (m *oneMonitor) Grab(r rfb.Rect) ([]byte, int, error) {
	area := m.area()
	if r.X < 0 || r.Y < 0 || r.X+r.W > area.W || r.Y+r.H > area.H {
		return nil, 0, ErrRetry
	}
	r.X, r.Y = r.X+area.X, r.Y+area.Y
	return m.Backend.Grab(r)
}

func (m *oneMonitor) PointerPos() (x, y int, ok bool) {
	x, y, ok = m.Backend.PointerPos()
	area := m.area()
	x, y = x-area.X, y-area.Y
	return x, y, ok && x >= 0 && y >= 0 && x < area.W && y < area.H
}

func (m *oneMonitor) Pointer(x, y int, buttons uint8) {
	area := m.area()
	m.Backend.Pointer(x+area.X, y+area.Y, buttons)
}

// Owner passes on the desktop's user when the display knows it.
func (m *oneMonitor) Owner() (uid, gid int, ok bool) {
	if o, is := m.Backend.(SessionOwner); is {
		return o.Owner()
	}
	return 0, 0, false
}

// Gone passes on the end of the display when the display reports it.
func (m *oneMonitor) Gone() <-chan struct{} {
	if l, is := m.Backend.(Lifetime); is {
		return l.Gone()
	}
	return nil
}
