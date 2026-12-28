// SPDX-License-Identifier: AGPL-3.0-or-later

'use client';

import { useCallback, useEffect, useRef, useState } from 'react';

// idle → copied | failed → idle (after a moment)
export type CopyState = 'idle' | 'copied' | 'failed';

// writeClipboard puts text on the clipboard. navigator.clipboard exists
// only on HTTPS and localhost; a self-hosted console reached over plain
// HTTP has none, and there the old selection-based way still works.
export async function writeClipboard(text: string): Promise<boolean> {
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch {
    // fall through to the older way
  }
  try {
    const area = document.createElement('textarea');
    area.value = text;
    area.setAttribute('readonly', '');
    area.style.position = 'fixed';
    area.style.opacity = '0';
    document.body.appendChild(area);
    area.select();
    const ok = document.execCommand('copy');
    area.remove();
    return ok;
  } catch {
    return false;
  }
}

// useCopy is the one copy button behaviour. There were six, with three
// behaviours: silent on failure, throwing on plain HTTP, and reporting
// failure but never success.
export function useCopy(resetMs = 1500) {
  const [state, setState] = useState<CopyState>('idle');
  const timer = useRef<ReturnType<typeof setTimeout> | null>(null);

  useEffect(
    () => () => {
      if (timer.current) clearTimeout(timer.current);
    },
    [],
  );

  const copy = useCallback(
    async (text: string) => {
      const ok = await writeClipboard(text);
      if (timer.current) clearTimeout(timer.current);
      setState(ok ? 'copied' : 'failed');
      timer.current = setTimeout(() => setState('idle'), ok ? resetMs : resetMs * 2);
      return ok;
    },
    [resetMs],
  );

  return { state, copy, copied: state === 'copied', failed: state === 'failed' };
}
