// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, expect, it, vi, beforeEach } from 'vitest';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { PendingPeersList } from './PendingPeersList';
import { approvePeerAction, rejectPeerAction } from '@/lib/actions';
import type { Peer } from '@/lib/types';

vi.mock('next-intl', () => {
  const translate = (key: string) => key;
  return { useTranslations: () => translate };
});

vi.mock('@/lib/actions', () => ({
  approvePeerAction: vi.fn(async () => ({ ok: true as const })),
  rejectPeerAction: vi.fn(async () => ({ ok: true as const })),
}));

const peer = {
  id: 'p1',
  hostname: 'laptop',
  os: 'linux',
  ip: '100.64.0.9',
  createdAt: new Date().toISOString(),
} as unknown as Peer;

describe('PendingPeersList', () => {
  beforeEach(() => {
    vi.mocked(approvePeerAction).mockClear();
    vi.mocked(rejectPeerAction).mockClear();
  });

  it('asks once before rejecting', async () => {
    const user = userEvent.setup();
    render(<PendingPeersList peers={[peer]} />);
    await user.click(screen.getByRole('button', { name: 'reject' }));
    expect(rejectPeerAction).not.toHaveBeenCalled();
    await user.click(screen.getByRole('button', { name: 'rejectConfirm' }));
    expect(rejectPeerAction).toHaveBeenCalledWith('p1');
  });

  it('shows progress on the button that was pressed, not the other one', async () => {
    let finish: (v: { ok: true }) => void = () => {};
    vi.mocked(rejectPeerAction).mockImplementationOnce(
      () => new Promise((resolve) => { finish = resolve; }) as never,
    );
    const user = userEvent.setup();
    render(<PendingPeersList peers={[peer]} />);
    await user.click(screen.getByRole('button', { name: 'reject' }));
    await user.click(screen.getByRole('button', { name: 'rejectConfirm' }));
    // "working" is on reject; approve keeps its name and is disabled.
    expect(await screen.findByRole('button', { name: 'working' })).toBeDisabled();
    expect(screen.getByRole('button', { name: 'approve' })).toBeDisabled();
    finish({ ok: true });
    await waitFor(() => expect(screen.getByRole('button', { name: 'approve' })).toBeEnabled());
  });

  it('shows a request that never arrived as an error on the row', async () => {
    vi.mocked(approvePeerAction).mockRejectedValueOnce(new Error('offline'));
    const user = userEvent.setup();
    render(<PendingPeersList peers={[peer]} />);
    await user.click(screen.getByRole('button', { name: 'approve' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('requestFailed');
    expect(screen.getByRole('button', { name: 'approve' })).toBeEnabled();
  });
});
