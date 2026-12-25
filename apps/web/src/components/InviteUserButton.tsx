// SPDX-License-Identifier: AGPL-3.0-or-later

'use client';

import { useRef, useState } from 'react';
import { useTranslations } from 'next-intl';

import { inviteUserAction } from '@/lib/actions';
import { useDialogA11y } from '@/hooks/useDialogA11y';
import { useSecretDialog } from '@/hooks/useSecretDialog';

// InviteUserButton wraps the /users header's"Invite user" button
// with a modal that posts to /api/v1/invitations and shows the
// plaintext token once in a result view. Mirrors NewPeerButton's
// mint flow — same useDialogA11y, same FormView → ResultView state
// machine, same deferred reset on close.
//
// Currently the redeem (accept-on-OIDC-callback) path is not wired
// in the controller, so the result modal carries a prominent honest
//"don't share this yet" warning. The accept-flow PR will remove
// that warning + drop in a real share affordance.
export function InviteUserButton() {
 const t = useTranslations('users.newInvite');
 // closed → form → submitting → revealed; see lib/secretDialog.
 const dlg = useSecretDialog<{
 id: string;
 email: string;
 token: string;
 expiresAt: string;
 emailSent: boolean;
 }>(t('requestFailed'));
 const [email, setEmail] = useState('');
 const [isAdmin, setIsAdmin] = useState(false);
 // Whether the last refusal was "already invited", which the form
 // words differently.
 const [duplicate, setDuplicate] = useState(false);
 const state = dlg.state;

 function open() {
 setEmail('');
 setIsAdmin(false);
 setDuplicate(false);
 dlg.open();
 }

 function submit() {
 setDuplicate(false);
 void dlg.submit(async () => {
 const res = await inviteUserAction({ email, isAdmin });
 if (res.ok) {
 return {
 ok: true,
 result: { id: res.id, email: res.email, token: res.token, expiresAt: res.expiresAt, emailSent: res.emailSent },
 };
 }
 setDuplicate(Boolean(res.duplicate));
 return { ok: false, error: res.error };
 });
 }

 return (
 <>
 <button
 type="button"
 onClick={open}
 className="rounded-full bg-bamboo-50 px-4 py-1.5 text-[13px] font-medium text-ink-950 transition-colors hover:bg-bamboo-100"
 >
 {t('button')}
 </button>
 {state.kind !== 'closed' && (
 <Modal onClose={dlg.dismiss} title={state.kind === 'revealed' ? t('resultTitle') : t('formTitle')}>
 {state.kind === 'revealed' ? (
 <ResultView
 email={state.result.email}
 token={state.result.token}
 expiresAt={state.result.expiresAt}
 emailSent={state.result.emailSent}
 onDone={dlg.close}
 />
 ) : (
 <FormView
 email={email}
 isAdmin={isAdmin}
 pending={state.kind === 'submitting'}
 error={state.kind === 'form' && state.error ? { msg: state.error, duplicate } : null}
 onEmailChange={setEmail}
 onIsAdminChange={setIsAdmin}
 onSubmit={submit}
 onCancel={dlg.close}
 />
 )}
 </Modal>
 )}
 </>
 );
}

// Modal mirrors NewPeerButton's inline primitive. Kept inline rather
// than promoted to a shared component until a third surface needs it.
function Modal({
 onClose,
 title,
 children,
}: {
 onClose: () => void;
 title: string;
 children: React.ReactNode;
}) {
 const panelRef = useRef<HTMLDivElement>(null);
 useDialogA11y({ open: true, onClose, panelRef, trapTab: true });

 return (
 <div className="fixed inset-0 z-50 flex items-center justify-center">
 <div className="absolute inset-0 bg-ink-950/80" onClick={onClose} />
 <div
 ref={panelRef}
 role="dialog"
 aria-modal="true"
 aria-label={title}
 className="relative w-full max-w-md rounded-2xl bg-ink-900 shadow-xl ring-1 ring-[#777]/20"
 >
 <header className="border-b border-ink-800 px-5 py-3 dark:border-ink-800">
 <h2 className="text-base font-semibold text-bamboo-50">{title}</h2>
 </header>
 <div className="px-5 py-4">{children}</div>
 </div>
 </div>
 );
}

function FormView({
 email,
 isAdmin,
 pending,
 error,
 onEmailChange,
 onIsAdminChange,
 onSubmit,
 onCancel,
}: {
 email: string;
 isAdmin: boolean;
 pending: boolean;
 error: { msg: string; duplicate: boolean } | null;
 onEmailChange: (v: string) => void;
 onIsAdminChange: (v: boolean) => void;
 onSubmit: () => void;
 onCancel: () => void;
}) {
 const t = useTranslations('users.newInvite');
 return (
 <form
 onSubmit={(e) => {
 e.preventDefault();
 onSubmit();
 }}
 className="space-y-4"
 >
 <p className="text-sm text-bamboo-200/70">{t('formHint')}</p>

 <label className="block space-y-1 text-sm">
 <span className="text-bamboo-100">{t('emailLabel')}</span>
 <input
 type="email"
 required
 autoFocus
 value={email}
 disabled={pending}
 onChange={(e) => onEmailChange(e.target.value)}
 placeholder={t('emailPlaceholder')}
 className="w-full rounded border border-bamboo-200/30 bg-ink-950 px-2 py-1.5 text-sm text-bamboo-50 outline-none focus:border-bamboo-300 focus:ring-1 focus:ring-bamboo-300 dark:bg-ink-900 dark:text-bamboo-50"
 />
 </label>

 <label className="flex items-center gap-2 text-sm">
 <input
 type="checkbox"
 checked={isAdmin}
 disabled={pending}
 onChange={(e) => onIsAdminChange(e.target.checked)}
 />
 <span className="text-bamboo-100">{t('isAdminLabel')}</span>
 </label>
 <p className="-mt-2 text-xs text-bamboo-200/60">{t('isAdminHint')}</p>

 {error && (
 <div className="rounded-md border border-red-300 px-3 py-2 text-sm text-red-700 dark:border-red-900/50 dark:text-red-400">
 {error.duplicate ? t('errorDuplicate') : `${t('error')} ${error.msg}`}
 </div>
 )}

 <div className="flex justify-end gap-2 pt-2">
 <button
 type="button"
 onClick={onCancel}
 disabled={pending}
 className="rounded-full bg-[#777]/20 px-4 py-1.5 text-[13px] text-bamboo-100 transition-colors hover:bg-[#777]/30 hover:text-bamboo-50 disabled:opacity-50"
 >
 {t('cancel')}
 </button>
 <button
 type="submit"
 disabled={pending || email.trim() === ''}
 className="rounded-full bg-bamboo-50 px-4 py-1.5 text-[13px] font-medium text-ink-950 transition-colors hover:bg-bamboo-100"
 >
 {pending ? t('working') : t('submit')}
 </button>
 </div>
 </form>
 );
}

function ResultView({
 email,
 token,
 expiresAt,
 emailSent,
 onDone,
}: {
 email: string;
 token: string;
 expiresAt: string;
 emailSent: boolean;
 onDone: () => void;
}) {
 const t = useTranslations('users.newInvite');
 // Top hint flips on whether the controller's SMTP relay accepted
 // the invite email. When sent, the token below is a backup the
 // admin can still copy if email gets stuck in spam. When not sent
 // (SMTP unconfigured or relay failure), we surface that honestly
 // so the admin knows they need to share the token manually.
 return (
 <div className="space-y-4">
 <p className="text-sm text-bamboo-100">
 {emailSent ? t('resultHintEmailed', { email }) : t('resultHint')}
 </p>
 {!emailSent && (
 <p className="text-xs text-bamboo-200/60">{t('emailNotConfigured')}</p>
 )}
 <p className="text-xs text-bamboo-200/60">
 {t('emailLabel')}: <span className="font-medium">{email}</span>
 </p>

 <CopyableField label={t('tokenLabel')} value={token} mono secret />

 <p className="font-mono text-[11px] text-bamboo-200/40">{expiresAt}</p>

 {/* Redeem-flow warning is now informational rather than a
 blocker — accept-flow shipped in #85. Kept the copy until
 we audit that staging confirms end-to-end works. Future
 PR removes the warning entirely. */}
 <div className="rounded-md border border-amber-300 px-3 py-2 text-xs text-amber-700 dark:border-amber-900/50 dark:text-amber-400">
 {t('oneShotWarning')}
 </div>

 <div className="flex justify-end">
 <button
 type="button"
 onClick={onDone}
 className="rounded-full bg-bamboo-50 px-4 py-1.5 text-[13px] font-medium text-ink-950 transition-colors hover:bg-bamboo-100"
 >
 {t('done')}
 </button>
 </div>
 </div>
 );
}

function CopyableField({
 label,
 value,
 mono,
 secret,
}: {
 label: string;
 value: string;
 mono?: boolean;
 secret?: boolean;
}) {
 const t = useTranslations('users.newInvite');
 const [copied, setCopied] = useState(false);

 async function copy() {
 try {
 await navigator.clipboard.writeText(value);
 setCopied(true);
 setTimeout(() => setCopied(false), 1500);
 } catch {
 // Clipboard API can fail in non-secure contexts; the value is
 // still visible for manual copy.
 }
 }

 return (
 <div className="space-y-1">
 <label className="text-xs uppercase tracking-wide text-bamboo-200/60">
 {label}
 </label>
 <div className="flex gap-2">
 <input
 type="text"
 value={value}
 readOnly
 className={`flex-1 select-all rounded border border-bamboo-200/30 bg-ink-900 px-2 py-1.5 text-xs text-bamboo-50 dark:bg-ink-900 dark:text-bamboo-50 ${
 mono ? 'font-mono' : ''
 } ${secret ? 'tracking-tight' : ''}`}
 onFocus={(e) => e.target.select()}
 />
 <button
 type="button"
 onClick={copy}
 className="rounded-full bg-[#777]/20 px-2 text-xs text-bamboo-100 transition-colors hover:bg-[#777]/30 hover:text-bamboo-50"
 >
 {copied ? t('copied') : t('copy')}
 </button>
 </div>
 </div>
 );
}
