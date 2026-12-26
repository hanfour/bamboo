// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, expect, it } from 'vitest';
import { devicesByOwner } from './ownerDevices';

describe('devicesByOwner', () => {
  it('counts devices and the online ones per owner, whatever the case of the address', () => {
    expect(
      devicesByOwner([
        { ownerEmail: 'Kai@example.com', status: 'online' },
        { ownerEmail: 'kai@example.com', status: 'offline' },
        { ownerEmail: 'mei@example.com', status: 'online' },
        { status: 'online' },
      ]),
    ).toEqual({ 'kai@example.com': { total: 2, online: 1 }, 'mei@example.com': { total: 1, online: 1 } });
  });
});
