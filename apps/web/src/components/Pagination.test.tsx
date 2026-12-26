// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, expect, it, vi } from 'vitest';
import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { Pagination } from './Pagination';
import { usePaging } from '@/hooks/usePaging';

vi.mock('next-intl', () => ({
  useTranslations: () => (key: string, values?: Record<string, number>) =>
    values ? `${key} ${Object.values(values).join(' ')}` : key,
}));

function List({ items, scope }: { items: number[]; scope?: string }) {
  const paging = usePaging(items, scope, 10);
  return (
    <div>
      <ul>
        {paging.rows.map((n) => (
          <li key={n}>row {n}</li>
        ))}
      </ul>
      <Pagination page={paging} setPage={paging.setPage} />
    </div>
  );
}

const list = (n: number) => Array.from({ length: n }, (_, i) => i + 1);

describe('a paged list', () => {
  it('has no foot when everything fits on one page', () => {
    render(<List items={list(10)} />);
    expect(screen.getAllByRole('listitem')).toHaveLength(10);
    expect(screen.queryByRole('navigation')).toBeNull();
  });

  it('shows one page, says which rows, and moves to the next', async () => {
    const user = userEvent.setup();
    render(<List items={list(25)} />);
    expect(screen.getAllByRole('listitem')).toHaveLength(10);
    expect(screen.getByRole('status')).toHaveTextContent('range 1 10 25');
    expect(screen.getByRole('button', { name: 'previous' })).toBeDisabled();

    await user.click(screen.getByRole('button', { name: 'next' }));
    expect(screen.getByText('row 11')).toBeInTheDocument();
    expect(screen.queryByText('row 1')).toBeNull();
    expect(screen.getByRole('status')).toHaveTextContent('range 11 20 25');

    await user.click(screen.getByRole('button', { name: 'next' }));
    expect(screen.getAllByRole('listitem')).toHaveLength(5);
    expect(screen.getByRole('button', { name: 'next' })).toBeDisabled();
  });

  it('starts at the first page when the filter changes', async () => {
    const user = userEvent.setup();
    const { rerender } = render(<List items={list(25)} scope="all" />);
    await user.click(screen.getByRole('button', { name: 'next' }));
    rerender(<List items={list(25)} scope="online" />);
    expect(screen.getByText('row 1')).toBeInTheDocument();
  });

  // The last page's rows can vanish while it is on screen.
  it('moves back when the page it was on no longer exists', async () => {
    const user = userEvent.setup();
    const { rerender } = render(<List items={list(21)} />);
    await user.click(screen.getByRole('button', { name: 'next' }));
    await user.click(screen.getByRole('button', { name: 'next' }));
    expect(screen.getByText('row 21')).toBeInTheDocument();
    rerender(<List items={list(20)} />);
    expect(screen.getByText('row 20')).toBeInTheDocument();
    expect(screen.getByRole('status')).toHaveTextContent('range 11 20 20');
  });
});
