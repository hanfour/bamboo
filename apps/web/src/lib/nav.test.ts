// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, expect, it } from 'vitest';
import { SUBPAGES, isActiveSection, subpageOf } from './nav';

describe('isActiveSection', () => {
  it('marks the page itself and pages below it', () => {
    expect(isActiveSection('/peers', '/peers')).toBe(true);
    expect(isActiveSection('/peers/abc', '/peers')).toBe(true);
    expect(isActiveSection('/peers', '/users')).toBe(false);
  });

  it('marks the dashboard only on the dashboard', () => {
    expect(isActiveSection('/', '/')).toBe(true);
    expect(isActiveSection('/peers', '/')).toBe(false);
  });

  // These five pages had no entry of their own and marked nothing, so
  // the sidebar showed no current page at all.
  it('marks Settings on every page reached from it', () => {
    for (const path of Object.keys(SUBPAGES)) {
      expect(isActiveSection(path, '/settings'), path).toBe(true);
      expect(isActiveSection(path, '/peers'), path).toBe(false);
    }
  });

  it('does not confuse a page with one that shares its first letters', () => {
    expect(subpageOf('/relays-old')).toBeNull();
    expect(subpageOf('/relays/eu')?.path).toBe('/relays');
  });
});
