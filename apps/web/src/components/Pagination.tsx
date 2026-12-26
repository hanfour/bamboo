// SPDX-License-Identifier: AGPL-3.0-or-later

'use client';

import { useTranslations } from 'next-intl';
import type { Page } from '@/lib/paging';

// Pagination is the foot of a paged list: which rows are shown, out of
// how many, and the way to the others. A list that fits on one page has
// no foot.
export function Pagination({
  page,
  setPage,
}: {
  page: Pick<Page<unknown>, 'page' | 'pages' | 'from' | 'to' | 'total'>;
  setPage: (page: number) => void;
}) {
  const t = useTranslations('common.paging');
  if (page.pages <= 1) return null;
  const button =
    'h-8 rounded-full border border-[#777]/30 px-4 text-[13px] text-bamboo-50 transition-colors hover:bg-[#777]/15 disabled:cursor-not-allowed disabled:opacity-40 disabled:hover:bg-transparent';
  return (
    <nav aria-label={t('label')} className="mt-4 flex flex-wrap items-center justify-between gap-3">
      {/* Announced when it changes, so a screen reader hears that the
          rows under it are different ones. */}
      <p role="status" className="text-[13px] text-quiet">
        {t('range', { from: page.from, to: page.to, total: page.total })}
      </p>
      <div className="flex items-center gap-2">
        <button type="button" className={button} disabled={page.page <= 1} onClick={() => setPage(page.page - 1)}>
          {t('previous')}
        </button>
        <span className="text-[13px] text-quiet">{t('position', { page: page.page, pages: page.pages })}</span>
        <button
          type="button"
          className={button}
          disabled={page.page >= page.pages}
          onClick={() => setPage(page.page + 1)}
        >
          {t('next')}
        </button>
      </div>
    </nav>
  );
}
