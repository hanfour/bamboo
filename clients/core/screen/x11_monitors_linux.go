// SPDX-License-Identifier: Apache-2.0

//go:build linux

package screen

import (
	"github.com/jezek/xgb/randr"
	"github.com/jezek/xgb/xproto"

	"github.com/hanfour/bamboo/clients/core/rfb"
)

// Monitors lists the screens of the X desktop, in the server's order.
func (b *x11) Monitors() ([]Monitor, error) {
	if err := initExt(b.conn, "RANDR", randr.Init); err != nil {
		return nil, err
	}
	// The server answers GetMonitors only to a client that has said
	// it speaks RandR 1.5.
	if _, err := randr.QueryVersion(b.conn, 1, 5).Reply(); err != nil {
		return nil, err
	}
	reply, err := randr.GetMonitors(b.conn, b.root, true).Reply()
	if err != nil {
		return nil, err
	}
	out := make([]Monitor, 0, len(reply.Monitors))
	for _, m := range reply.Monitors {
		name := ""
		if n, err := xproto.GetAtomName(b.conn, m.Name).Reply(); err == nil {
			name = n.Name
		}
		out = append(out, Monitor{
			Name:    name,
			Rect:    rfb.Rect{X: int(m.X), Y: int(m.Y), W: int(m.Width), H: int(m.Height)},
			Primary: m.Primary,
		})
	}
	return out, nil
}
