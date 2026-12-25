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
- Links were exercised through the HTTP API and with WireGuard state in
  unit tests. This repository's CI has no kernel WireGuard, so a
  two-machine run of the reporting client is not covered there.
