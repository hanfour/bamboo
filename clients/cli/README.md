# clients/cli

`bamboo` — the command-line client for the bamboo mesh VPN.

**License:** source is Apache 2.0 — see [LICENSE-APACHE](../../LICENSE-APACHE).
The binary links `clients/core`, which is AGPLv3 for now, so a distributed
`bamboo` binary is subject to AGPLv3 terms. See [LICENSING.md](../../LICENSING.md).

## Status

Pre-alpha. The four core subcommands work end-to-end on Linux; other
platforms surface `ErrUnsupported` with a hint to use the platform app.

| Command | What it does |
| --- | --- |
| `bamboo up` | Register with the controller, build a WireGuard config, bring up the interface. Blocks until Ctrl-C. |
| `bamboo down` | Remove the WireGuard interface. Useful if `up` was killed. |
| `bamboo status` | Print interface state via `wgctrl`: peer set, last handshake, transfer counters. |
| `bamboo version` | Print version + commit + build date. |

## Build

```bash
# from repo root
make build
./bin/bamboo --help
```

## Identity

A stable Curve25519 private key is persisted at
`$XDG_CONFIG_HOME/bamboo/private_key` (mode 0600) on first `bamboo up`.
Subsequent runs reuse it, so the controller sees the same peer across
reboots. Delete the file to rotate.

## Walkthroughs

### Path A — tenant-slug fallback (zero-config, dev only)

```bash
sudo ./bin/bamboo up --addr=controller.example.com:8080 --tenant=my-team
# Ctrl-C tears the interface down
```

### Path B — pre-auth key over HTTPS (normal for a deployed controller)

Mint a key in the Web UI (Peers, Add peer) or with `POST /api/v1/preauth-keys`, then:

```bash
sudo env BAMBOO_AUTH_KEY=bka_..._... ./bin/bamboo up --server https://bamboo.example.com
```

`--server` is the controller's public URL. The client uses it for REST and
for gRPC over TLS on the same host and port 443, so the reverse proxy must
route gRPC to the controller (the single-VPS Caddyfile does). Passing the key
through `BAMBOO_AUTH_KEY` keeps it out of the process list. `--tenant` is
ignored when a key is set; the tenant comes from the key.

Every flag below also reads an environment variable when the flag is absent:
`BAMBOO_SERVER`, `BAMBOO_ADDR`, `BAMBOO_TENANT`, `BAMBOO_AUTH_KEY`,
`BAMBOO_HOSTNAME`, `BAMBOO_IFACE`. A flag wins over its variable.

### Path C — run as a service (Linux, systemd)

```bash
sudo env BAMBOO_AUTH_KEY=bka_..._... ./bin/bamboo install-service --server https://bamboo.example.com
journalctl -u bamboo -f
```

This writes `/etc/bamboo/bamboo.env` (mode 0600) and `/etc/systemd/system/bamboo.service`,
then enables and starts it. The device key and the peer session token are kept
in `/var/lib/bamboo`, so a restart re-registers the same peer and does not
redeem a single-use key a second time. If the machine stays off longer than the
session lifetime, the stored key is used again, so give long-lived servers a
reusable key. `bamboo uninstall-service` removes the unit and keeps the key and
environment file.

### Path D — local controller without TLS

```bash
sudo ./bin/bamboo up --addr=localhost:8080 --auth-key=bka_..._...
```

### Inspecting state

```bash
sudo ./bin/bamboo status
```

### Manual cleanup

```bash
sudo ./bin/bamboo down
```

## Screens

Open the desktop of one of your devices from another. Pixels and input go
device to device inside WireGuard; the controller is not involved.

```bash
# On the device to share (Linux with an X11 session or a wlroots Wayland compositor):
sudo ./bin/bamboo up --screen ...

# On the device you sit at, with the tunnel up:
./bin/bamboo screens            # opens http://127.0.0.1:54111
./bin/bamboo screens build-box  # straight to one device
```

The viewer lists every mesh device that answers on the screen port. A shared
screen is also a plain VNC server on the device's mesh address, port 5900, so
Screens, macOS Screen Sharing (`vnc://<mesh-ip>`) and TigerVNC work as they
are. Each sharing device serves the same viewer itself at
`http://<mesh-ip>:54111`, which is the way in from a phone.

Drop a file on the picture to send it: it lands in the Downloads folder of
the desktop user on that device (`--screen-files <folder>` to choose another,
`--screen-files off` to refuse). The *Files* button lists that same folder and
downloads a file from it on a click; nothing else on the device is offered.

The *Sound* button in the browser viewer plays what the device plays. The
sharing device needs `parec` (package `pulseaudio-utils`) and PulseAudio or
PipeWire's PulseAudio service; without it the button is not shown. Sound is
sent uncompressed, about 1.5 Mbit/s while something plays and nothing while
the device is quiet. VNC apps get no sound. `--screen-audio off` turns it off.

Only devices currently in the mesh can connect. To ask for a password as
well, put it in a file and pass `--screen-password-file`, or set
`BAMBOO_SCREEN_PASSWORD`. `--screen-view-only` lets peers watch but not
control. `--screen-display :1` picks a display; by default the running
desktop session is found, and sharing waits if nobody is logged in yet. With
several monitors, `--screen-monitor 2` (or a monitor's name, or `primary`)
shares just that one.

A Mac is shared by turning on System Settings → General → Sharing → Screen
Sharing; sign in from the viewer with an account of that Mac. Windows, or
anything else, is shared by running a VNC server on port 5900.

Without a mesh:

```bash
./bin/bamboo screen serve --display test     # a test picture, no desktop needed
./bin/bamboo screen capture 100.64.0.7 -o shot.png
```

Limits: the sharing side needs X11 or a wlroots Wayland compositor such as
sway or Hyprland (`--screen-display wayland` picks Wayland explicitly; GNOME
and KDE on Wayland are not supported yet); sound in the browser viewer only.
Design and
details: [`docs/design/2026-12-25-screens.md`](../../docs/design/2026-12-25-screens.md).

## Why root?

Bringing up a WireGuard interface needs `CAP_NET_ADMIN` (manage links,
addresses, routes; talk to the wireguard kernel module). The macOS /
iOS PacketTunnelProvider takes the same trust via the system VPN
configuration prompt; that path lives under `clients/apple/`.

## Tracking

- [Sprint 2 — Issue #13](https://github.com/hanfour/bamboo/issues/13) Peer registration handshake
