// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, expect, it } from 'vitest';
import { actionState, type ActionState } from './action';

type S = ActionState<'approve' | 'reject'>;
const idle: S = { kind: 'idle' };

describe('actionState', () => {
  it('says which action is running', () => {
    const s = actionState(idle, { type: 'start', name: 'reject', run: 1 });
    expect(s).toEqual({ kind: 'running', name: 'reject', run: 1 });
  });

  it('starts nothing while one is running', () => {
    const running = actionState(idle, { type: 'start', name: 'reject', run: 1 });
    expect(actionState(running, { type: 'start', name: 'approve', run: 2 })).toBe(running);
    expect(actionState(running, { type: 'reset' })).toBe(running);
  });

  it('keeps the error with the action that failed', () => {
    const running = actionState(idle, { type: 'start', name: 'approve', run: 1 });
    const failed = actionState(running, { type: 'fail', run: 1, error: 'nope' });
    expect(failed).toEqual({ kind: 'failed', name: 'approve', error: 'nope' });
    expect(actionState(failed, { type: 'reset' })).toEqual(idle);
    expect(actionState(failed, { type: 'start', name: 'approve', run: 2 }).kind).toBe('running');
  });

  it('ignores the end of an earlier run', () => {
    const second = actionState(idle, { type: 'start', name: 'approve', run: 2 });
    expect(actionState(second, { type: 'done', run: 1 })).toBe(second);
    expect(actionState(second, { type: 'fail', run: 1, error: 'old' })).toBe(second);
  });
});
