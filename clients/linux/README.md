# clients/linux

Linux daemon + CLI.

**License:** Apache 2.0 — see [LICENSE-APACHE](../../LICENSE-APACHE).

## Status

Packaging notes only. The Linux agent is the `bamboo` CLI in
[`clients/cli`](../cli), which brings up WireGuard through `clients/core`.
DEB / RPM packaging and a systemd unit are not built yet.

## Stack

- Go 1.23+
- systemd unit
- WireGuard kernel module where the kernel has it; otherwise WireGuard
  runs inside the `bamboo` process on a TUN device (needs `/dev/net/tun`).
  `BAMBOO_USERSPACE=1` forces the latter. Either way the control socket
  is the standard one, so `wg show` and `bamboo status` work.
- DEB / RPM packages
