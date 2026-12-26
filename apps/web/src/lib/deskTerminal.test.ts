// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, expect, it } from 'vitest';
import {
  OUTPUT_LIMIT,
  appendOutput,
  canClose,
  canStart,
  canType,
  chunkDecoder,
  deskTerminal,
  type DeskTerminal,
} from './deskTerminal';

const idle: DeskTerminal = { kind: 'idle' };
const open: DeskTerminal = { kind: 'open', opId: 'a' };

describe('deskTerminal', () => {
  it('opens and ends with the shell', () => {
    expect(deskTerminal(idle, { type: 'started', opId: 'a' })).toEqual(open);
    expect(deskTerminal(open, { type: 'exited', opId: 'a' })).toEqual(idle);
  });

  it('is dropped, not stuck, when the stream breaks', () => {
    const dropped = deskTerminal(open, { type: 'streamBroke', opId: 'a' });
    expect(dropped).toEqual({ kind: 'dropped', opId: 'a' });
    expect(canType(dropped)).toBe(false);
    expect(canStart(dropped)).toBe(true);
    expect(canClose(dropped)).toBe(true);
    expect(deskTerminal(dropped, { type: 'closed' })).toEqual(idle);
    expect(deskTerminal(dropped, { type: 'started', opId: 'b' })).toEqual({ kind: 'open', opId: 'b' });
  });

  it('ignores news about a shell that was replaced', () => {
    const b: DeskTerminal = { kind: 'open', opId: 'b' };
    expect(deskTerminal(b, { type: 'exited', opId: 'a' })).toBe(b);
    expect(deskTerminal(b, { type: 'streamBroke', opId: 'a' })).toBe(b);
  });

  it('offers only what the state allows', () => {
    expect([canStart(idle), canType(idle), canClose(idle)]).toEqual([true, false, false]);
    expect([canStart(open), canType(open), canClose(open)]).toEqual([false, true, true]);
  });
});

describe('chunkDecoder', () => {
  const chunk = (bytes: number[]) => JSON.stringify({ data: btoa(String.fromCharCode(...bytes)) });

  it('keeps a character split across two chunks whole', () => {
    const bytes = Array.from(new TextEncoder().encode('竹'));
    const decode = chunkDecoder();
    const out = decode(chunk(bytes.slice(0, 1))) + decode(chunk(bytes.slice(1)));
    expect(out).toBe('竹');
  });
});

describe('appendOutput', () => {
  it('keeps the newest output within the limit', () => {
    const out = appendOutput('a'.repeat(OUTPUT_LIMIT), 'tail');
    expect(out.length).toBe(OUTPUT_LIMIT);
    expect(out.endsWith('tail')).toBe(true);
  });
});
