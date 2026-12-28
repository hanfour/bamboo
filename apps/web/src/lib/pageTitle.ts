// SPDX-License-Identifier: AGPL-3.0-or-later

import { getTranslations } from 'next-intl/server';

// pageTitle names a page in the browser tab, the history and to a
// screen reader after navigation. Every page used to be titled
// "bamboo", so tabs and the back menu could not be told apart.
//
//   export const generateMetadata = () => pageTitle('peers');
//
// The layout's template adds the product name.
export async function pageTitle(namespace: string): Promise<{ title: string }> {
  const t = await getTranslations(namespace);
  return { title: t('title') };
}
