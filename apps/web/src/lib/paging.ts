// SPDX-License-Identifier: AGPL-3.0-or-later

// Paging for lists the console already holds in full. The controller
// returns every device, user and key in one answer; rendering them all
// made a tenant with a thousand devices a page of a thousand rows.
// Showing one page at a time keeps the page short and its foot within
// reach. It does not make the request smaller — that needs the API.

export const PAGE_SIZE = 25;

export type Page<T> = {
  rows: T[];
  // page is 1-based and always a page that exists.
  page: number;
  pages: number;
  // from and to are the 1-based positions of the first and last row
  // shown; both 0 for an empty list.
  from: number;
  to: number;
  total: number;
};

// pageOf cuts one page out of items. A page past the end — the list
// shrank, a filter narrowed it — becomes the last one, never an empty
// table with rows still hidden behind it.
export function pageOf<T>(items: readonly T[], page: number, size: number = PAGE_SIZE): Page<T> {
  const total = items.length;
  const pages = Math.max(1, Math.ceil(total / size));
  const current = Math.min(Math.max(1, Math.floor(page) || 1), pages);
  const start = (current - 1) * size;
  const rows = items.slice(start, start + size);
  return {
    rows,
    page: current,
    pages,
    from: total === 0 ? 0 : start + 1,
    to: start + rows.length,
    total,
  };
}
