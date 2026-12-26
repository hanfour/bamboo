// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, expect, it, vi } from 'vitest';
import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { useRef } from 'react';
import { useDialogA11y } from './useDialogA11y';

function Dialog({ onClose, closeOnEscape }: { onClose: () => void; closeOnEscape?: boolean }) {
  const ref = useRef<HTMLDivElement>(null);
  useDialogA11y({ open: true, onClose, panelRef: ref, trapTab: true, closeOnEscape });
  return (
    <div ref={ref} role="dialog">
      <button type="button">first</button>
      <button type="button">last</button>
    </div>
  );
}

describe('useDialogA11y', () => {
  it('closes on Escape by default', async () => {
    const onClose = vi.fn();
    render(<Dialog onClose={onClose} />);
    await userEvent.setup().keyboard('{Escape}');
    expect(onClose).toHaveBeenCalledTimes(1);
  });

  it('leaves a show-once dialog open on Escape', async () => {
    const onClose = vi.fn();
    render(<Dialog onClose={onClose} closeOnEscape={false} />);
    await userEvent.setup().keyboard('{Escape}');
    expect(onClose).not.toHaveBeenCalled();
  });

  it('moves focus in and keeps Tab inside', async () => {
    const user = userEvent.setup();
    render(<Dialog onClose={() => {}} />);
    await vi.waitFor(() => expect(screen.getByRole('button', { name: 'first' })).toHaveFocus());
    await user.tab();
    expect(screen.getByRole('button', { name: 'last' })).toHaveFocus();
    await user.tab();
    expect(screen.getByRole('button', { name: 'first' })).toHaveFocus();
  });

  it('stops the page behind from scrolling while open', () => {
    const { unmount } = render(<Dialog onClose={() => {}} />);
    expect(document.body.style.overflow).toBe('hidden');
    unmount();
    expect(document.body.style.overflow).toBe('');
  });
});
