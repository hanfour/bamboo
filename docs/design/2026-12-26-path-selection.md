# Choosing the path to a peer

How a device decides, per peer, between a direct WireGuard path and the
relay, and when it changes its mind. The code is the fallback monitor in
`clients/cli/internal/sync/relay_fallback.go`.

## What it was, measured

Two real clients in two network namespaces, a real controller and a real
relay (the set-up described in `2026-12-25-network-links.md`):

| Case | Before | After |
|---|---|---|
| Peers that can only meet through the relay: time until traffic passes | 67 s | 7.1 s |
| Healthy direct pair, relay configured, left alone | sent to the relay after about 75 s; 3904 → 542 Mbit/s | still direct after 200 s; 3506 Mbit/s |
| Relayed pair whose direct path opens | stayed on the relay for good | direct again at the next probe slot (18–19 s) |
| Direct path cut under traffic | not measured before | traffic passes again after 17 s |

Times are from the second device's start and include about two seconds
in which each client waits for a STUN answer that cannot come in the
test environment (it was six; see below).

## The rules

1. **Fall back in seconds.** A peer with no direct handshake
   `DirectGrace` (4 s) after it was first seen is sent through the relay.
   WireGuard tries a handshake at once and again five seconds later, so
   the second try already goes through the relay.
2. **Judge a connected path by answers, not by the handshake's age.**
   WireGuard renews a handshake only every two minutes; the earlier
   60-second limit on its age sent every healthy tunnel to the relay.
   A direct path is dead when traffic has gone unanswered for 15 s
   (WireGuard answers data within ten), or when nothing at all has
   arrived for 80 s (two idle ends hear each other every 50).
3. **Try direct again, both ends at once.** Every 30 seconds on the wall
   clock, a relayed peer's endpoint is put back to its direct candidate
   and three pings are sent through the tunnel. If WireGuard is then
   hearing from a direct address, the peer stays direct; otherwise it
   returns to the relay and the next try uses the next candidate. After
   five minutes on the relay only every fourth slot is used. Because the
   slots are on the wall clock, both ends send towards each other at the
   same moment, which is what a pair behind address translators needs.
4. **Follow the other end.** WireGuard moves a peer's endpoint to
   wherever the last authentic packet came from. If that puts a peer on
   the relay proxy, or takes it off, the monitor adopts it.

A failed try costs a busy pair almost nothing: the first packet that
still arrives through the relay moves WireGuard back to it.

Start-up also waited six seconds where no STUN server answers (three
tries of two seconds). The three tries now share two seconds.

## Limits

- Measured with both clients on one host. No address translator stood
  between them, so rule 3's simultaneous sending is untested for the
  case it is meant for.
- The test kernel has no `netem`, so nothing here was measured with
  packet loss or added delay. The relay carries WireGuard inside a
  WebSocket (TCP), which is expected to do badly under loss; that is
  not measured and not changed.
- A try needs ICMP echo to the peer's mesh address to be answered. Where
  it is not, a relayed pair with no other traffic stays on the relay.
- The slots need the two clocks to agree to within about half a second.
- Linux client only; the Apple client has its own logic.
