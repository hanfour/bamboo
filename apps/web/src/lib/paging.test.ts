// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, expect, it } from 'vitest';
import { pageOf } from './paging';

const list = (n: number) => Array.from({ length: n }, (_, i) => i + 1);

describe('pageOf', () => {
  it('shows a short list whole, on one page', () => {
    const p = pageOf(list(7), 1, 25);
    expect(p).toMatchObject({ page: 1, pages: 1, from: 1, to: 7, total: 7 });
    expect(p.rows).toEqual(list(7));
  });

  it('cuts pages and counts positions from 1', () => {
    const p = pageOf(list(60), 2, 25);
    expect(p).toMatchObject({ page: 2, pages: 3, from: 26, to: 50, total: 60 });
    expect(p.rows[0]).toBe(26);
  });

  it('ends on a short last page', () => {
    expect(pageOf(list(60), 3, 25)).toMatchObject({ from: 51, to: 60 });
  });

  // The list can shrink under the reader: a device is deleted, a search
  // narrows it. The page asked for may no longer exist.
  it('falls back to the last page when the one asked for is gone', () => {
    expect(pageOf(list(26), 5, 25)).toMatchObject({ page: 2, from: 26, to: 26 });
  });

  it('treats nonsense as the first page', () => {
    for (const page of [0, -3, Number.NaN]) {
      expect(pageOf(list(30), page, 25).page, String(page)).toBe(1);
    }
  });

  it('has one empty page for an empty list', () => {
    expect(pageOf([], 1, 25)).toMatchObject({ rows: [], page: 1, pages: 1, from: 0, to: 0, total: 0 });
  });

  it('never loses or repeats a row across pages', () => {
    const all = list(103);
    const seen: number[] = [];
    for (let page = 1; page <= pageOf(all, 1, 25).pages; page++) seen.push(...pageOf(all, page, 25).rows);
    expect(seen).toEqual(all);
  });
});
