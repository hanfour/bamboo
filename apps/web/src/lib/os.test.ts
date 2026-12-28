// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, expect, it } from 'vitest';
import { osName } from './os';

describe('osName', () => {
  it('names the systems people know', () => {
    expect(osName('darwin')).toBe('macOS');
    expect(osName('Windows')).toBe('Windows');
    expect(osName('ios')).toBe('iOS');
  });
  it('keeps what it does not know and dashes what is missing', () => {
    expect(osName('plan9')).toBe('plan9');
    expect(osName('')).toBe('—');
    expect(osName(undefined)).toBe('—');
  });
});
