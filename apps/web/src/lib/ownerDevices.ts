// SPDX-License-Identifier: AGPL-3.0-or-later

import type { Peer } from './types';

export type OwnerDevices = Record<string, { total: number; online: number }>;

// devicesByOwner counts each person's devices, keyed by the address they
// sign in with (lower-cased: the two lists come from different tables).
// Devices nobody owns — joined with a key — are in nobody's count.
export function devicesByOwner(peers: readonly Pick<Peer, 'ownerEmail' | 'status'>[]): OwnerDevices {
  const out: OwnerDevices = {};
  for (const p of peers) {
    if (!p.ownerEmail) continue;
    const key = p.ownerEmail.toLowerCase();
    const row = (out[key] ??= { total: 0, online: 0 });
    row.total += 1;
    if (p.status === 'online') row.online += 1;
  }
  return out;
}
