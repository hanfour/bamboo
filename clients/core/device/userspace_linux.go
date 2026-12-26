// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build linux

package device

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"syscall"

	"github.com/vishvananda/netlink"
	"golang.zx2c4.com/wireguard/conn"
	wgdevice "golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/ipc"
	"golang.zx2c4.com/wireguard/tun"
)

// UserspaceEnv forces the userspace engine even where the kernel has
// WireGuard: BAMBOO_USERSPACE=1. Useful for testing the fallback, and
// on kernels whose module misbehaves.
const UserspaceEnv = "BAMBOO_USERSPACE"

// userspace is WireGuard running inside this process on a TUN device,
// for hosts whose kernel has no WireGuard: containers, older kernels,
// locked-down distributions. It serves the same control socket
// wireguard-go does (/var/run/wireguard/<name>.sock), so everything
// that configures or reads the kernel device — this package's wgctrl
// calls, `bamboo status`, `wg show` — works on it unchanged.
type userspace struct {
	dev  *wgdevice.Device
	uapi net.Listener
}

// kernelLacksWireGuard reports whether adding a WireGuard link failed
// because the kernel does not know the type, as opposed to a failure
// the userspace engine would not fix (no permission, name taken).
func kernelLacksWireGuard(err error) bool {
	return errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EAFNOSUPPORT)
}

func userspaceForced() bool {
	v := os.Getenv(UserspaceEnv)
	return v == "1" || v == "true"
}

// startUserspace creates the TUN device, runs WireGuard on it and
// opens the control socket. The returned link is the TUN interface,
// which takes addresses and routes exactly as a kernel link does.
func startUserspace(name string, mtu int) (*userspace, netlink.Link, error) {
	tdev, err := tun.CreateTUN(name, mtu)
	if err != nil {
		return nil, nil, fmt.Errorf("create tun: %w", err)
	}
	logger := &wgdevice.Logger{
		Verbosef: func(string, ...any) {},
		Errorf:   func(format string, args ...any) { slog.Warn("wireguard: " + fmt.Sprintf(format, args...)) },
	}
	dev := wgdevice.NewDevice(tdev, conn.NewDefaultBind(), logger)

	file, err := ipc.UAPIOpen(name)
	if err != nil {
		dev.Close()
		return nil, nil, fmt.Errorf("control socket: %w", err)
	}
	listener, err := ipc.UAPIListen(name, file)
	if err != nil {
		_ = file.Close()
		dev.Close()
		return nil, nil, fmt.Errorf("control socket listen: %w", err)
	}
	go func() {
		for {
			c, err := listener.Accept()
			if err != nil {
				return // closed
			}
			go dev.IpcHandle(c)
		}
	}()

	link, err := netlink.LinkByName(name)
	if err != nil {
		_ = listener.Close()
		dev.Close()
		return nil, nil, fmt.Errorf("find tun link: %w", err)
	}
	return &userspace{dev: dev, uapi: listener}, link, nil
}

// Close stops WireGuard and removes the interface: a TUN device lives
// only as long as the process holding it.
func (u *userspace) Close() {
	_ = u.uapi.Close()
	u.dev.Close()
}
