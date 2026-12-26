// SPDX-License-Identifier: AGPL-3.0-or-later

// Where a page sits in the console. The sidebar lists seven sections;
// five more pages are reached from Settings and belong to it. Both the
// sidebar's "current" mark and the breadcrumb read this one table, so a
// page cannot be in one and missing from the other.

// SUBPAGES maps a page outside the sidebar to the section it belongs to
// and the message namespace that holds its title.
export const SUBPAGES: Record<string, { parent: string; titleNamespace: string }> = {
  '/preauth-keys': { parent: '/settings', titleNamespace: 'preAuthKeys' },
  '/webhooks': { parent: '/settings', titleNamespace: 'webhooks' },
  '/relays': { parent: '/settings', titleNamespace: 'relays' },
  '/ingress': { parent: '/settings', titleNamespace: 'ingress' },
  '/api-tokens': { parent: '/settings', titleNamespace: 'apiTokens' },
};

// subpageOf returns the entry a path falls under, if any.
export function subpageOf(pathname: string) {
  for (const [path, entry] of Object.entries(SUBPAGES)) {
    if (pathname === path || pathname.startsWith(path + '/')) return { path, ...entry };
  }
  return null;
}

// isActiveSection says whether the sidebar entry `href` is where the
// reader is: on that page, below it, or on a page that belongs to it.
export function isActiveSection(pathname: string, href: string): boolean {
  if (href === '/') return pathname === '/';
  if (pathname === href || pathname.startsWith(href + '/')) return true;
  return subpageOf(pathname)?.parent === href;
}
