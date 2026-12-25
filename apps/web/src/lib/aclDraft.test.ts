// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, expect, it } from 'vitest';
import { isDirty, isStale, rebase, startDraft } from './aclDraft';

describe('aclDraft', () => {
  it('remembers the revision a draft was started from', () => {
    const d = startDraft('allow all', 7);
    expect(d).toEqual({ text: 'allow all', base: 7 });
    expect(isStale(d, 7)).toBe(false);
    // The policy moved on (a rollback, another admin): the draft is
    // still based on 7 and must be sent as such.
    expect(isStale(d, 9)).toBe(true);
    expect(d.base).toBe(7);
  });

  it('is dirty only when the text differs from the saved policy', () => {
    expect(isDirty(null, 'a')).toBe(false);
    expect(isDirty(startDraft('a', 1), 'a')).toBe(false);
    expect(isDirty(startDraft('b', 1), 'a')).toBe(true);
  });

  it('rebases by decision, keeping the text', () => {
    const d = rebase(startDraft('mine', 7), 9);
    expect(d).toEqual({ text: 'mine', base: 9 });
    expect(isStale(d, 9)).toBe(false);
  });

  it('has no stale or dirty draft when nothing is edited', () => {
    expect(isStale(null, 3)).toBe(false);
  });
});
