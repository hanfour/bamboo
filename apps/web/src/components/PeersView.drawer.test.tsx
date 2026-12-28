// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, expect, it, vi } from 'vitest';
import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { PeersView } from './PeersView';
import type { Peer } from '@/lib/types';

vi.mock('next-intl', () => {
  const translate = (key: string) => key;
  return { useTranslations: () => translate };
});

const push = vi.fn();
vi.mock('next/navigation', () => ({
  useRouter: () => ({ push }),
  usePathname: () => '/peers',
  useSearchParams: () => new URLSearchParams(),
}));

vi.mock('./PeerTable', () => ({
  PeerTable: ({ peers, onSelect }: { peers: Peer[]; onSelect: (id: string) => void }) => (
    <ul>
      {peers.map((p) => (
        <li key={p.id}>
          <button type="button" onClick={() => onSelect(p.id)}>
            {p.hostname}
          </button>
        </li>
      ))}
    </ul>
  ),
}));
vi.mock('./PeerDrawer', () => ({
  PeerDrawer: ({ open, loading, onClose }: { open: boolean; loading?: boolean; onClose: () => void }) => (
    <div data-testid="drawer" data-open={String(open)} data-loading={String(Boolean(loading))}>
      <button type="button" onClick={onClose}>
        close-drawer
      </button>
    </div>
  ),
}));
vi.mock('./PendingPeersList', () => ({ PendingPeersList: () => null }));

const mac = {
  id: '1',
  tenantId: 't',
  hostname: 'mac-mini',
  ip: '100.64.0.1',
  tags: [],
  os: 'linux',
  status: 'online',
  endpoints: [],
  createdAt: '2026-01-01T00:00:00Z',
  approvalStatus: 'approved',
} as unknown as Peer;

function view(selectedId?: string) {
  return (
    <PeersView
      peers={[mac]}
      selectedId={selectedId}
      selectedPeer={selectedId ? { kind: 'ok', value: mac } : null}
      selectedEvents={[]}
      selectedConnectionEvents={[]}
      selectedRouteConflicts={[]}
      selectedBandwidth={[]}
      actions={null}
    />
  );
}

// The drawer follows the URL, and the server confirms the URL only
// after fetching everything the drawer shows. A click used to change
// nothing on screen until then.
describe('PeersView drawer', () => {
  it('opens on the click and shows it is loading until the server answers', async () => {
    const user = userEvent.setup();
    const { rerender } = render(view());
    const drawer = screen.getByTestId('drawer');
    expect(drawer).toHaveAttribute('data-open', 'false');

    await user.click(screen.getByRole('button', { name: 'mac-mini' }));
    expect(push).toHaveBeenCalledWith('/peers?selected=1', { scroll: false });
    expect(drawer).toHaveAttribute('data-open', 'true');
    expect(drawer).toHaveAttribute('data-loading', 'true');

    rerender(view('1')); // the server answered
    expect(drawer).toHaveAttribute('data-open', 'true');
    expect(drawer).toHaveAttribute('data-loading', 'false');
  });

  it('closes on the click', async () => {
    const user = userEvent.setup();
    const { rerender } = render(view('1'));
    const drawer = screen.getByTestId('drawer');
    expect(drawer).toHaveAttribute('data-open', 'true');

    await user.click(screen.getByRole('button', { name: 'close-drawer' }));
    expect(drawer).toHaveAttribute('data-open', 'false');

    rerender(view());
    expect(drawer).toHaveAttribute('data-open', 'false');
  });
});
