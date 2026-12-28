// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package screen

import "fmt"

// OpenDisplay opens a local display for sharing. On this platform the
// system's own screen sharing service is the host; the bamboo viewer
// connects to it through the gateway.
func OpenDisplay(_, _ string) (Backend, error) {
	return nil, fmt.Errorf("%w: capture is implemented for Linux only (X11 and wlroots Wayland)", ErrNoDisplay)
}
