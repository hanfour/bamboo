// SPDX-License-Identifier: AGPL-3.0-or-later

'use client';

import { Pagination } from './Pagination';
import { usePaging } from '@/hooks/usePaging';
import { useState, useTransition } from 'react';
import { useTranslations } from 'next-intl';
import { eraseUserAction, signOutAllSessionsAction } from '@/lib/actions';
import type { User } from '@/lib/types';
import type { OwnerDevices } from '@/lib/ownerDevices';

// UsersTable mirrors PeerTable's visual vocabulary (hairline border,
// uppercase tracking-wide header, no row-fill, divide-y rows). Same
// dot-status convention for role: bamboo-500 solid for admin, hollow
// zinc ring for member — single accent reserved for"elevated" state.
//
// Admin actions (§4 P2 GDPR Article 17 erasure — #208): an
// inline-confirm "Erase" button appears in the Actions column only
// when the caller is admin AND the target is not the caller. Self-
// erase is blocked server-side too; hiding the button keeps the UI
// honest without a backend round-trip.
export function UsersTable({
 users,
 meId,
 meIsAdmin,
 devices = null,
}: {
 users: User[];
 meId: string;
 meIsAdmin: boolean;
 devices?: OwnerDevices | null;
}) {
 const t = useTranslations('users');
 const paging = usePaging(users);
 if (users.length === 0) {
 return <UsersEmptyState />;
 }
 return (
 <div className="overflow-x-auto">
 <table className="w-full text-[13px]">
 <thead className="border-b border-[#777]/20 text-left text-xs font-medium text-quiet">
 <tr>
 <th className="px-4 py-3 font-medium">{t('columns.user')}</th>
 <th className="px-4 py-3 font-medium">{t('columns.role')}</th>
 {devices && <th className="px-4 py-3 font-medium">{t('columns.devices')}</th>}
 <th className="px-4 py-3 font-medium">{t('columns.provider')}</th>
 <th className="px-4 py-3 font-medium">{t('columns.createdAt')}</th>
 <th className="px-4 py-3 font-medium">{t('columns.lastSeen')}</th>
 {meIsAdmin && <th className="px-4 py-3 font-medium">{t('columns.actions')}</th>}
 </tr>
 </thead>
 <tbody className="divide-y divide-[#777]/20">
 {paging.rows.map((u) => (
 <tr key={u.id} className="text-bamboo-100">
 <td className="px-4 py-3">
 <div className="flex items-center gap-3">
 <Avatar email={u.email} />
 <div className="min-w-0">
 <div className="truncate font-medium text-bamboo-50">
 {u.displayName || u.email}
 </div>
 {u.displayName ? (
 <div className="truncate text-xs text-quiet">
 {u.email}
 </div>
 ) : null}
 </div>
 </div>
 </td>
 <td className="px-4 py-3">
 <RoleBadge admin={Boolean(u.isAdmin)} />
 </td>
 {devices && <DevicesCell row={devices[u.email.toLowerCase()]} online={(count) => t('devicesOnline', { count })} />}
 <td className="px-4 py-3 text-xs text-quiet">
 <ProviderLabel provider={u.oidcProvider} />
 </td>
 <td className="px-4 py-3 text-xs text-quiet">
 {formatDate(u.createdAt)}
 </td>
 <td suppressHydrationWarning className="px-4 py-3 text-xs text-quiet">
 {formatRelative(u.updatedAt)}
 </td>
 {meIsAdmin && (
 <td className="px-4 py-3 text-xs">
 <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
 {/* sign-out-all is allowed on self (the admin can
 invalidate their own other-device sessions); erase
 is blocked on self server-side, hidden client-side */}
 <SignOutAllSessionsButton id={u.id} email={u.email} isSelf={u.id === meId} />
 {u.id === meId ? null : <EraseUserButton id={u.id} email={u.email} />}
 </div>
 </td>
 )}
 </tr>
 ))}
 </tbody>
 </table>
 <Pagination page={paging} setPage={paging.setPage} />
 </div>
 );
}

// SignOutAllSessionsButton fires the slice-3b force-sign-out via
// /api/v1/admin/users/{id}/sign-out-all (#218). Two-step confirm
// matching the EraseUserButton vocabulary; the dialog warns when
// the target is the caller (the click will sign the admin out of
// the current session on the next request).
//
// Backend response is 200 with the new sessionVersion; we just
// revalidate the list (the UI doesn't surface the counter today,
// the audit log is where operators verify the action landed).
function SignOutAllSessionsButton({
 id,
 email,
 isSelf,
}: {
 id: string;
 email: string;
 isSelf: boolean;
}) {
 const t = useTranslations('users.actions');
 const [confirming, setConfirming] = useState(false);
 const [error, setError] = useState<string | null>(null);
 const [pending, startTransition] = useTransition();

 if (error) {
 return (
 <div className="space-y-1">
 <span className="text-bad">{error}</span>
 <button
 type="button"
 onClick={() => setError(null)}
 className="text-quiet underline hover:text-bamboo-50"
 >
 {t('dismiss')}
 </button>
 </div>
 );
 }

 if (confirming) {
 return (
 <div className="flex items-center gap-2">
 <span className="text-warn">
 {isSelf ? t('confirmSignOutAllSelf') : t('confirmSignOutAll', { email })}
 </span>
 <button
 type="button"
 disabled={pending}
 onClick={() =>
 startTransition(async () => {
 const res = await signOutAllSessionsAction(id);
 if (!res.ok) {
 setError(res.error ?? 'unknown error');
 }
 setConfirming(false);
 })
 }
 className="font-medium text-warn underline hover:text-amber-300 disabled:opacity-50"
 >
 {pending ? t('working') : t('confirmYes')}
 </button>
 <button
 type="button"
 disabled={pending}
 onClick={() => setConfirming(false)}
 className="text-quiet underline hover:text-bamboo-50 disabled:opacity-50"
 >
 {t('cancel')}
 </button>
 </div>
 );
 }

 return (
 <button
 type="button"
 onClick={() => setConfirming(true)}
 className="text-quiet underline hover:text-amber-400"
 >
 {t('signOutAll')}
 </button>
 );
}

// EraseUserButton runs the §4 P2 GDPR Article 17 erasure via the
// /api/v1/admin/users/{id}/erase endpoint (#208). Two-step
// confirmation because the operation is irreversible — the
// controller hard-DELETEs the user row + scrubs invitations + writes
// an immutable audit entry. The confirm prompt shows the target
// email so an operator who mis-clicked still has a chance to back
// out.
//
// Errors surface inline next to the button: 400 (self-erase, but
// hidden above so this would only fire if me.id is wrong), 403
// (caller stopped being admin between page load and click — log
// out / log in), 404 (target erased by another admin since this
// list loaded — page refresh shows the change).
function EraseUserButton({ id, email }: { id: string; email: string }) {
 const t = useTranslations('users.actions');
 const [confirming, setConfirming] = useState(false);
 const [error, setError] = useState<string | null>(null);
 const [pending, startTransition] = useTransition();

 if (error) {
 return (
 <div className="space-y-1">
 <span className="text-bad">{error}</span>
 <button
 type="button"
 onClick={() => setError(null)}
 className="text-quiet underline hover:text-bamboo-50"
 >
 {t('dismiss')}
 </button>
 </div>
 );
 }

 if (confirming) {
 return (
 <div className="flex items-center gap-2">
 <span className="text-warn">{t('confirmErase', { email })}</span>
 <button
 type="button"
 disabled={pending}
 onClick={() =>
 startTransition(async () => {
 const res = await eraseUserAction(id);
 if (!res.ok) {
 setError(res.error ?? 'unknown error');
 }
 setConfirming(false);
 })
 }
 className="font-medium text-bad underline hover:text-red-300 disabled:opacity-50"
 >
 {pending ? t('working') : t('confirmYes')}
 </button>
 <button
 type="button"
 disabled={pending}
 onClick={() => setConfirming(false)}
 className="text-quiet underline hover:text-bamboo-50 disabled:opacity-50"
 >
 {t('cancel')}
 </button>
 </div>
 );
 }

 return (
 <button
 type="button"
 onClick={() => setConfirming(true)}
 className="text-quiet underline hover:text-red-400"
 >
 {t('erase')}
 </button>
 );
}

function Avatar({ email }: { email: string }) {
 const initial = email[0]?.toUpperCase() ?? '?';
 return (
 <span
 aria-hidden
 className="flex h-8 w-8 shrink-0 items-center justify-center rounded-full bg-ink-900 text-xs font-medium text-bamboo-100 dark:bg-ink-900 dark:text-bamboo-100"
 >
 {initial}
 </span>
 );
}

function RoleBadge({ admin }: { admin: boolean }) {
 const t = useTranslations('users.role');
 // Dot + label, same vocabulary as PeerTable status. bamboo-500
 // solid for admin (the brand accent reads as"elevated"), hollow
 // zinc ring for member.
 const dot = admin
 ? 'bg-bamboo-500'
 : 'border border-zinc-400 bg-transparent ';
 return (
 <span className="inline-flex items-center gap-2 text-xs text-bamboo-100">
 <span aria-hidden className={`h-1.5 w-1.5 rounded-full ${dot}`} />
 {t(admin ? 'admin' : 'member')}
 </span>
 );
}

const KNOWN_PROVIDERS = new Set(['google', 'github']);

function ProviderLabel({ provider }: { provider?: string }) {
 const t = useTranslations('users.provider');
 if (!provider) return <span>—</span>;
 if (KNOWN_PROVIDERS.has(provider)) {
 return <span>{t(provider as never)}</span>;
 }
 // Unknown provider (e.g. dev-fallback users) — show raw string so
 // operators can still see what came through.
 return <span>{provider}</span>;
}

function formatDate(iso: string): string {
 const d = new Date(iso);
 if (Number.isNaN(d.getTime())) return '—';
 return d.toISOString().slice(0, 10);
}

function formatRelative(iso: string): string {
 const ms = Date.now() - new Date(iso).getTime();
 if (!Number.isFinite(ms) || ms < 0) return '—';
 const s = Math.round(ms / 1000);
 if (s < 60) return `${s}s`;
 if (s < 3600) return `${Math.round(s / 60)}m`;
 if (s < 86_400) return `${Math.round(s / 3600)}h`;
 return `${Math.round(s / 86_400)}d`;
}

// UsersEmptyState replaces the prior one-line dashed-border empty
// state. Mirrors the DNS page's richer empty-card vocabulary
// (title + body in a soft warm-bordered card) so a brand-new
// tenant lands on something informative rather than a single grey
// sentence. The Invite-user button still lives on the page header
// above this block, so the call-to-action references it by name.
function UsersEmptyState() {
 const t = useTranslations('users.emptyCard');
 return (
 <div className="max-w-2xl space-y-3 rounded-lg border border-bamboo-200/30 bg-ink-900/40 p-6">
 <h2 className="text-base font-medium tracking-tight text-bamboo-50">
 {t('title')}
 </h2>
 <p className="text-sm leading-relaxed text-quiet">
 {t('body')}
 </p>
 <p className="text-xs text-quiet">{t('hint')}</p>
 </div>
 );
}

// How many devices the person has on the network, and how many are up.
function DevicesCell({ row, online }: { row: { total: number; online: number } | undefined; online: (count: number) => string }) {
 if (!row) return <td className="px-4 py-3 text-xs text-quiet">—</td>;
 return (
 <td className="whitespace-nowrap px-4 py-3 text-xs">
 <span className="tabular-nums text-bamboo-50">{row.total}</span>
 <span className="ml-2 inline-flex items-center gap-1.5 text-quiet">
 <span aria-hidden className={`h-1.5 w-1.5 rounded-full ${row.online > 0 ? 'bg-accent' : 'bg-bamboo-200/30'}`} />
 {online(row.online)}
 </span>
 </td>
 );
}
