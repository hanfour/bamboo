// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, expect, it, vi } from 'vitest';

vi.mock('next-intl/middleware', () => ({ default: () => () => undefined }));
vi.mock('@/i18n/routing', () => ({ routing: {} }));

import { config } from './middleware';

// Next compiles a matcher into an anchored regular expression.
const matches = (path: string) => new RegExp(`^${config.matcher[0]}$`).test(path);

describe('middleware matcher', () => {
  it('handles pages, with and without a locale', () => {
    for (const path of ['/', '/peers', '/zh-TW/peers', '/settings']) {
      expect(matches(path), path).toBe(true);
    }
  });

  // The pattern used to exclude everything that starts with "api", so
  // the API tokens page got no locale and was a 404.
  it('handles a page whose name starts with "api"', () => {
    expect(matches('/api-tokens')).toBe(true);
    expect(matches('/apiary')).toBe(true);
  });

  it('leaves API routes, Next internals and files alone', () => {
    for (const path of ['/api', '/api/auth/logout', '/_next/static/a.js', '/favicon.ico']) {
      expect(matches(path), path).toBe(false);
    }
  });
});
