// SPDX-License-Identifier: AGPL-3.0-or-later

// Shown at once on every navigation while a page waits for the
// controller. Every page fetches with no-store, so without this a
// click on the sidebar changed nothing until all of the next page's
// requests had answered. The shape — a title, a line, a block of rows —
// is the shape most pages have, so little moves when the page arrives.

import { useTranslations } from 'next-intl';

export default function PageLoading() {
  const t = useTranslations('common');
  return (
    <div role="status" aria-busy="true" className="space-y-8">
      <span className="sr-only">{t('loading')}</span>
      <div className="space-y-3">
        <div className="h-7 w-44 animate-pulse rounded-md bg-[#777]/15 motion-reduce:animate-none" />
        <div className="h-4 w-80 max-w-full animate-pulse rounded bg-[#777]/10 motion-reduce:animate-none" />
      </div>
      <div className="space-y-2">
        {[0, 1, 2, 3, 4, 5].map((i) => (
          <div key={i} className="h-11 animate-pulse rounded-lg bg-[#777]/10 motion-reduce:animate-none" />
        ))}
      </div>
    </div>
  );
}
