// SPDX-License-Identifier: AGPL-3.0-or-later

'use client';

import { useTranslations } from 'next-intl';
import { Link, usePathname } from '@/i18n/routing';
import { subpageOf } from '@/lib/nav';

// Breadcrumb shows the way back from a page that has no sidebar entry
// of its own: "Settings / API tokens". It sits in the layout, so it is
// there in every state of the page — loading, failed, empty — and a
// page cannot forget it. Pages listed in the sidebar render nothing.
export function Breadcrumb() {
  const t = useTranslations();
  const page = subpageOf(usePathname());
  if (!page) return null;
  return (
    <nav aria-label={t('nav.breadcrumb')} className="mb-4 text-[13px]">
      <ol className="flex items-center gap-2">
        <li>
          <Link href={page.parent} className="text-quiet underline-offset-4 hover:text-bamboo-50 hover:underline">
            {t('nav.settings')}
          </Link>
        </li>
        <li aria-hidden className="text-quiet">
          /
        </li>
        <li aria-current="page" className="text-bamboo-50">
          {t(`${page.titleNamespace}.title`)}
        </li>
      </ol>
    </nav>
  );
}
