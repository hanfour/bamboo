// SPDX-License-Identifier: AGPL-3.0-or-later

'use client';

import { useEffect } from 'react';
import { useRouter } from 'next/navigation';

// AutoRefresh asks the server for the page again every everyMs while
// the tab is visible, and once when it becomes visible again.
//
// It is a component of its own, placed by the page, so that it keeps
// running when the page shows an error: the timer used to live in the
// table it refreshed, and one failed read replaced the table with the
// error view — taking the timer with it, so the page never recovered
// by itself.
export function AutoRefresh({ everyMs }: { everyMs: number }) {
  const router = useRouter();
  useEffect(() => {
    const refresh = () => {
      if (document.visibilityState === 'visible') router.refresh();
    };
    const timer = setInterval(refresh, everyMs);
    document.addEventListener('visibilitychange', refresh);
    return () => {
      clearInterval(timer);
      document.removeEventListener('visibilitychange', refresh);
    };
  }, [router, everyMs]);
  return null;
}
