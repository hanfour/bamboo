// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, expect, it, vi } from 'vitest';
import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { NewPeerButton } from './NewPeerButton';
import { mintPreAuthKeyAction } from '@/lib/actions';

vi.mock('next-intl', () => {
  const translate = (key: string) => key;
  return { useTranslations: () => translate };
});

vi.mock('@/lib/actions', () => ({
  mintPreAuthKeyAction: vi.fn(async () => ({
    ok: true as const,
    id: 'k1',
    description: 'db',
    secret: 'bamboo-secret',
  })),
}));

describe('NewPeerButton', () => {
  it('sends the typed tags with the new key', async () => {
    const user = userEvent.setup();
    render(<NewPeerButton tenantSlug="default" />);

    await user.click(screen.getByRole('button', { name: 'button' }));
    await user.type(screen.getByLabelText('descriptionLabel'), 'db');
    await user.type(screen.getByLabelText('tagsLabel'), 'tag:db, prod');
    await user.click(screen.getByRole('button', { name: 'submit' }));

    expect(mintPreAuthKeyAction).toHaveBeenCalledWith({
      description: 'db',
      reusable: false,
      autoApprove: false,
      tags: ['db', 'prod'],
    });
    expect(await screen.findByText('resultTitle')).toBeInTheDocument();
  });

  it('keeps the one-time key on the screen until Done is pressed', async () => {
    const user = userEvent.setup();
    render(<NewPeerButton tenantSlug="default" />);
    await user.click(screen.getByRole('button', { name: 'button' }));
    await user.click(screen.getByRole('button', { name: 'submit' }));
    expect(await screen.findByText('resultTitle')).toBeInTheDocument();

    // Esc closes a form, not a secret that was never copied.
    await user.keyboard('{Escape}');
    expect(screen.getByText('resultTitle')).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: 'done' }));
    expect(screen.queryByText('resultTitle')).not.toBeInTheDocument();
  });

  it('closes an untouched form on Esc and opens it empty again', async () => {
    const user = userEvent.setup();
    render(<NewPeerButton tenantSlug="default" />);
    await user.click(screen.getByRole('button', { name: 'button' }));
    await user.type(screen.getByLabelText('descriptionLabel'), 'left over');
    await user.keyboard('{Escape}');
    expect(screen.queryByText('formTitle')).not.toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: 'button' }));
    expect(screen.getByLabelText('descriptionLabel')).toHaveValue('');
  });

  it('shows a request that never arrived as an error in the form', async () => {
    vi.mocked(mintPreAuthKeyAction).mockRejectedValueOnce(new Error('offline'));
    const user = userEvent.setup();
    render(<NewPeerButton tenantSlug="default" />);
    await user.click(screen.getByRole('button', { name: 'button' }));
    await user.click(screen.getByRole('button', { name: 'submit' }));
    expect(await screen.findByText(/requestFailed/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'submit' })).toBeEnabled();
  });
});
