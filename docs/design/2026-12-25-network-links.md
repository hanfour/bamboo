# Links and network history

What the console knew about a network was one line per device: "I am
direct" or "I am relayed", with one latency. That cannot answer the
question an admin actually has — *which two machines are going through
the relay, and since when* — and it kept no past at all.

## What a device reports

Every heartbeat (30 s) may carry `links`: one entry per peer the
device has a live WireGuard session with.

| Field | Meaning |
|---|---|
| `publicKey` | the far end |
| `path` | `direct`, or `relay` when the endpoint is the relay's local proxy |
| `latencyMs` | one ICMP round trip; absent when none was measured |
| `rxBytes`, `txBytes` | WireGuard's counters for that peer |
| `lastHandshakeAt` | unix seconds |

A session is live for three minutes after its last handshake. An
absent `links` means "this client does not report" and leaves the
stored rows alone; an empty list means "no tunnel is up" and clears
them.

**Measuring must not hold tunnels open.** A probe is traffic, and
traffic renews a WireGuard session. The client therefore pings only
tunnels that moved more than 1 KiB since the previous heartbeat — more
than a probe, a keepalive and a handshake together. An idle tunnel is
not probed, so it closes as it would have.

## What the controller keeps

- `peer_links`: the latest report per device, replaced whole on each
  heartbeat. Keys that are not devices of the same tenant are dropped
  by the insert's join, so a device cannot name a link into another
  tenant. Rows older than two minutes are not served.
- `network_samples`: one row per tenant per five minutes — devices,
  devices online, direct and relayed pairs, median latency, traffic
  totals. Kept thirty days.
- A device's own row takes its path and latency from its links when the
  client sends no path of its own (relayed when most of its tunnels
  are; the median of its round trips), its last handshake from the
  newest tunnel, and its traffic totals from the heartbeat. Before, the
  totals went only to the optional event store and the console showed
  no traffic without it.

## API

- `GET /api/v1/links` → `{links: [{a, b, path, latencyMs?, rxBytes,
  txBytes, lastHandshakeAt?, reporters}]}`. One entry per pair, `a` <
  `b`. Where the two ends disagree, the pair is relayed if either says
  so and the latency is the smaller measurement. Counters are `a`'s.
- `GET /api/v1/overview/history?hours=N` (default 24, at most 720) →
  `{samples: [...]}`, oldest first.
- `GET /api/v1/peers` accepts `q`, `status=online|offline`, `limit`
  (at most 500) and `offset`, and returns `total`, the number that
  matched. Without them it returns everything, as before.

## What the console does with it

- The map draws the tunnels pair by pair, relayed ones dashed and on
  top. Devices that many others connect to, and devices behind a relay,
  are drawn first when there are more than fit. With no links reported
  (older clients) it falls back to one line per device.
- "Direct connections" counts pairs, not devices.
- Each figure has its last 24 hours under it.
- A device's panel lists what it is connected to, relayed first.

## Limits

- Latency needs an ICMP socket (an unprivileged ping socket or root)
  and a peer that answers echo; otherwise the link is reported without
  one. IPv4 only.
- The list API filters after reading the tenant's devices; it bounds
  the response, not the query. The console still loads the whole list,
  because its counts, map and summary need it.

## How it was checked

Two real clients in two network namespaces, routed through the host,
against a real controller and Postgres, WireGuard running in userspace
(the test host's kernel has none). Started at the same instant in a new
tenant; 4 MB sent through the tunnel. The controller then served one
link, reported by both ends: direct, 1 ms, the handshake time and the
byte counts WireGuard showed.

A second run took away the route between the namespaces, so the two
could only meet through a real relay, and started the second device 20
seconds after the first. After the fix below they connected through
the relay; the controller served the link as `relay` from both ends,
and 114 downloads in a row went through it. (Three of the first 15
failed, right after the test's HTTP server was started; none after.
The cause was not established.)

The runs found five faults, fixed with them:

- **A peer that joined after a device started never got a relay
  fallback on that device.** The device's table of relay proxies was
  built once, at start; the fallback monitor ended if it was empty;
  and a relayed packet from a peer without a proxy was dropped. So of
  two devices that cannot reach each other directly, the earlier one
  never switched, and they never connected. The monitor now asks the
  live relay session, which opens a proxy on demand; every peer gets
  its own wait for a direct handshake from when it is first seen; and
  a relayed packet from a peer the controller lists opens its proxy at
  once, so one end's decision is enough.
- **A peer announced by an event got only its IPv4 address** as
  allowed, so IPv6 to a later-joined peer went nowhere until the next
  full refresh.

- **Two first requests for a new tenant** raced; the loser got a 500.
  `GetOrCreate` now reads the row the winner made.
- **Two devices started together never met.** The second registered
  after the first's registration but before its subscription, and the
  controller replays nothing. The controller now says when a
  subscription stands (a gRPC header) and the client fetches the device
  list at that point — on the first stream as on every later one.
- **No WireGuard in the kernel meant no client.** See
  `clients/core/device/userspace_linux.go`.
