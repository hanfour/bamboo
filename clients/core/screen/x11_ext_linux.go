// SPDX-License-Identifier: Apache-2.0

//go:build linux

package screen

import (
	"fmt"
	"sync"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
)

// The xgb library keeps the event and error decoders of every
// extension in two maps shared by all connections, and an extension's
// Init writes them without a lock while the reader of any other open
// connection reads them. A second connection opened next to a live
// one (a display found again, a second display) could therefore stop
// the process with "concurrent map read and map write".
//
// initExt lets the library write the maps the first time an extension
// is seen, and afterwards only registers the extension on the new
// connection, as long as the server places its events and errors where
// the first one did. Decoders are the same for every connection, so
// nothing else is needed.

type extBase struct{ event, err byte }

var (
	extMu   sync.Mutex
	extSeen = map[string]extBase{}
)

// initExt makes an extension usable on c. name is the extension's
// protocol name; lib is the library's Init for it.
func initExt(c *xgb.Conn, name string, lib func(*xgb.Conn) error) error {
	extMu.Lock()
	defer extMu.Unlock()
	reply, err := xproto.QueryExtension(c, uint16(len(name)), name).Reply() //nolint:gosec // G115: a short constant name
	if err != nil {
		return err
	}
	if !reply.Present {
		return fmt.Errorf("the X server has no %s extension", name)
	}
	base := extBase{event: reply.FirstEvent, err: reply.FirstError}
	if seen, ok := extSeen[name]; ok && seen == base {
		c.ExtLock.Lock()
		c.Extensions[name] = reply.MajorOpcode
		c.ExtLock.Unlock()
		return nil
	}
	// The first time, or a server that numbers the extension's events
	// differently: the shared maps have to be written.
	if err := lib(c); err != nil {
		return err
	}
	extSeen[name] = base
	return nil
}
