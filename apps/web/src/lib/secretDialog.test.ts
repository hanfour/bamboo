// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, expect, it } from 'vitest';
import { secretDialog, type SecretDialog, type SecretDialogEvent } from './secretDialog';

type S = SecretDialog<string>;
const run = (start: S, ...events: SecretDialogEvent<string>[]) => events.reduce(secretDialog, start);
const closed: S = { kind: 'closed' };

describe('secretDialog', () => {
  it('walks from closed to a revealed secret', () => {
    const s = run(closed, { type: 'open' }, { type: 'submit', run: 1 }, { type: 'succeeded', run: 1, result: 'key' });
    expect(s).toEqual({ kind: 'revealed', result: 'key' });
  });

  it('keeps a secret through the backdrop and Esc', () => {
    const revealed: S = { kind: 'revealed', result: 'key' };
    expect(run(revealed, { type: 'dismiss' })).toBe(revealed);
    expect(run(revealed, { type: 'close' })).toEqual(closed);
  });

  it('cannot be closed while the request is on its way', () => {
    const busy: S = { kind: 'submitting', run: 1 };
    expect(run(busy, { type: 'dismiss' })).toBe(busy);
    expect(run(busy, { type: 'close' })).toBe(busy);
    expect(run(busy, { type: 'submit', run: 2 })).toBe(busy);
  });

  it('returns to the form with the error', () => {
    const s = run(closed, { type: 'open' }, { type: 'submit', run: 1 }, { type: 'failed', run: 1, error: 'nope' });
    expect(s).toEqual({ kind: 'form', error: 'nope' });
    expect(run(s, { type: 'dismiss' })).toEqual(closed);
  });

  it('ignores the answer to an earlier attempt', () => {
    const second = run(
      closed,
      { type: 'open' },
      { type: 'submit', run: 1 },
      { type: 'failed', run: 1, error: 'x' },
      { type: 'submit', run: 2 },
    );
    expect(run(second, { type: 'succeeded', run: 1, result: 'old' })).toBe(second);
    expect(run(closed, { type: 'succeeded', run: 1, result: 'late' })).toBe(closed);
  });
});
