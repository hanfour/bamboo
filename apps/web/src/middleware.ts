import createMiddleware from 'next-intl/middleware';
import { routing } from '@/i18n/routing';

export default createMiddleware(routing);

export const config = {
  // Match every path except files with extensions, Next internals and
  // the /api routes. `api` is excluded as a whole segment: excluding
  // the prefix also excluded /api-tokens, which was a 404 in the
  // default locale.
  matcher: ['/((?!api(?:/|$)|_next|.*\\..*).*)'],
};
