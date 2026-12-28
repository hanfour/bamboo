// SPDX-License-Identifier: AGPL-3.0-or-later

import { fileURLToPath } from 'node:url';
import { defineConfig } from 'vitest/config';

// Vitest config for the web admin UI. No @vitejs/plugin-react: the
// automatic JSX runtime of Vite's own transformer (oxc since Vite 8) is
// enough to transform .tsx for component tests. jsdom is
// the default environment so component tests can render; pure lib tests
// run fine there too.
export default defineConfig({
  resolve: {
    alias: {
      '@': fileURLToPath(new URL('./src', import.meta.url)),
    },
  },
  oxc: {
    jsx: { runtime: 'automatic' },
  },
  test: {
    environment: 'jsdom',
    setupFiles: ['./vitest.setup.ts'],
    include: ['src/**/*.{test,spec}.{ts,tsx}'],
    css: false,
  },
});
