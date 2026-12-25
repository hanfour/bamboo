// SPDX-License-Identifier: AGPL-3.0-or-later

'use client';

// What a page shows when it throws while rendering or while an action
// runs — a request that never reached the server, a deploy between two
// clicks. Without this file Next replaces the whole app with its own
// blank error screen; here the sidebar stays and the page can be tried
// again in place.

import { useEffect } from 'react';
import { useTranslations } from 'next-intl';

export default function PageError({ error, reset }: { error: Error & { digest?: string }; reset: () => void }) {
  const t = useTranslations('common');
  useEffect(() => {
    console.error(error);
  }, [error]);
  return (
    <div role="alert" className="mx-auto flex max-w-md flex-col items-center px-6 py-20 text-center">
      <h1 className="text-lg font-medium text-bamboo-50">{t('errorTitle')}</h1>
      <p className="mt-2 text-[13px] leading-5 text-bamboo-200/60">{t('errorText')}</p>
      {error.digest && <p className="mt-2 font-mono text-[11px] text-bamboo-200/40">{error.digest}</p>}
      <button
        type="button"
        onClick={reset}
        className="mt-6 rounded-full bg-bamboo-50 px-4 py-1.5 text-[13px] font-medium text-ink-950 transition-colors hover:bg-bamboo-100"
      >
        {t('retry')}
      </button>
    </div>
  );
}
