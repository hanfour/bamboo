// SPDX-License-Identifier: AGPL-3.0-or-later

import { useTranslations } from 'next-intl';
import { Link } from '@/i18n/routing';

export default function NotFound() {
  const t = useTranslations('notFoundPage');
  return (
    <div className="mx-auto max-w-md space-y-4 py-16 text-center">
      <h1 className="text-2xl font-medium tracking-tight text-bamboo-50">{t('title')}</h1>
      <p className="text-sm text-quiet">{t('body')}</p>
      <Link
        href="/"
        className="inline-flex h-8 items-center rounded-full bg-bamboo-50 px-4 text-[13px] font-medium text-ink-950"
      >
        {t('home')}
      </Link>
    </div>
  );
}
