// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, expect, it, vi } from 'vitest';
import { render, screen } from '@testing-library/react';
import { PeerTable, screenUrl } from './PeerTable';
import type { Peer } from '@/lib/types';

vi.mock('next-intl', () => {
  const translate = (key: string) => key;
  return { useTranslations: () => translate };
});

vi.mock('./PeerRowMenu', () => ({ PeerRowMenu: () => null }));

function peer(over: Partial<Peer>): Peer {
  return {
    id: 'p',
    hostname: 'host',
    ip: '100.64.0.2',
    tags: [],
    os: 'linux',
    status: 'online',
    ...over,
  } as Peer;
}

describe('PeerTable screen link', () => {
  it('offers the screen of an online device that shares it, and no other', () => {
    render(
      <PeerTable
        peers={[
          peer({ id: 'a', hostname: 'sharing', ip: '100.64.0.2', screenSharing: true }),
          peer({ id: 'b', hostname: 'asleep', ip: '100.64.0.3', screenSharing: true, status: 'offline' }),
          peer({ id: 'c', hostname: 'private', ip: '100.64.0.4' }),
        ]}
        onSelect={() => {}}
      />,
    );
    const links = screen.getAllByRole('link', { name: 'screen.open' });
    expect(links).toHaveLength(1);
    expect(links[0]).toHaveAttribute('href', 'http://100.64.0.2:54111/');
    expect(links[0]).toHaveAttribute('target', '_blank');
    expect(links[0]).toHaveAttribute('rel', expect.stringContaining('noopener'));
  });

  it('brackets an IPv6 address', () => {
    expect(screenUrl('fd7a::2')).toBe('http://[fd7a::2]:54111/');
  });
});
