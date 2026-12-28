// SPDX-License-Identifier: AGPL-3.0-or-later

import { afterEach, describe, expect, it, vi } from 'vitest';
import { act, renderHook } from '@testing-library/react';
import { useCopy, writeClipboard } from './useCopy';

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

function stubClipboard(clipboard: unknown) {
  Object.defineProperty(navigator, 'clipboard', { value: clipboard, configurable: true });
}

describe('writeClipboard', () => {
  it('uses the clipboard when the page has one', async () => {
    const writeText = vi.fn(async () => {});
    stubClipboard({ writeText });
    expect(await writeClipboard('secret')).toBe(true);
    expect(writeText).toHaveBeenCalledWith('secret');
  });

  it('falls back on plain HTTP, where there is no clipboard object', async () => {
    stubClipboard(undefined);
    const exec = vi.fn(() => true);
    (document as unknown as { execCommand: unknown }).execCommand = exec;
    expect(await writeClipboard('secret')).toBe(true);
    expect(exec).toHaveBeenCalledWith('copy');
    expect(document.querySelector('textarea')).toBeNull();
  });

  it('reports failure instead of throwing', async () => {
    stubClipboard({ writeText: vi.fn(async () => { throw new Error('denied'); }) });
    (document as unknown as { execCommand: unknown }).execCommand = vi.fn(() => false);
    expect(await writeClipboard('secret')).toBe(false);
  });
});

describe('useCopy', () => {
  it('says copied, then goes back to idle', async () => {
    vi.useFakeTimers();
    stubClipboard({ writeText: vi.fn(async () => {}) });
    const { result } = renderHook(() => useCopy(1000));
    await act(async () => {
      await result.current.copy('x');
    });
    expect(result.current.state).toBe('copied');
    act(() => {
      vi.advanceTimersByTime(1000);
    });
    expect(result.current.state).toBe('idle');
    vi.useRealTimers();
  });

  it('says failed when nothing was copied', async () => {
    stubClipboard(undefined);
    (document as unknown as { execCommand: unknown }).execCommand = vi.fn(() => false);
    const { result } = renderHook(() => useCopy());
    await act(async () => {
      await result.current.copy('x');
    });
    expect(result.current.failed).toBe(true);
  });
});
