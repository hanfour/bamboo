// SPDX-License-Identifier: AGPL-3.0-or-later

import { useTranslations } from 'next-intl';
import { PreAuthKeyTable } from '@/components/PreAuthKeyTable';
import { FetchErrorState } from '@/components/FetchErrorState';
import { fetchPreAuthKeys } from '@/lib/api';
import type { PreAuthKey } from '@/lib/types';
import { pageTitle } from '@/lib/pageTitle';

export const generateMetadata = () => pageTitle('preAuthKeys');

export default async function PreAuthKeysPage() {
 const keys = await fetchPreAuthKeys();
 // Pre-auth-key management is admin-only: in prod mode a non-admin
 // user hitting this page should see"you need admin", not an empty
 // table.
 if (keys.kind !== 'ok') {
 return <FetchErrorState kind={keys.kind} />;
 }
 return <PreAuthKeysView keys={keys.value} />;
}

function PreAuthKeysView({ keys }: { keys: PreAuthKey[] }) {
 const t = useTranslations('preAuthKeys');
 return (
 <div className="space-y-6">
 <header className="flex items-center justify-between">
 <h1 className="text-2xl font-medium tracking-tight text-bamboo-50">{t("title")}</h1>
 </header>
 <p className="text-[13px] text-quiet">{t('subtitle')}</p>
 <PreAuthKeyTable keys={keys} />
 </div>
 );
}
