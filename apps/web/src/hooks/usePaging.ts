// SPDX-License-Identifier: AGPL-3.0-or-later

'use client';

import { useState } from 'react';
import { PAGE_SIZE, pageOf, type Page } from '@/lib/paging';

// usePaging holds which page of a list is on screen.
//
// `scope` names what the list is a list of — the filter and search in
// force. When it changes, the reader is looking at a different list and
// starts at its first page; page 3 of "offline" means nothing in
// "online". Within a scope the page is kept, and pageOf moves it back
// if rows disappear.
export function usePaging<T>(
  items: readonly T[],
  scope: string = '',
  size: number = PAGE_SIZE,
): Page<T> & { setPage: (page: number) => void } {
  const [at, setAt] = useState({ scope, page: 1 });
  const page = at.scope === scope ? at.page : 1;
  return { ...pageOf(items, page, size), setPage: (next) => setAt({ scope, page: next }) };
}
