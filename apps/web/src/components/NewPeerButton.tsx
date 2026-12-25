// SPDX-License-Identifier: AGPL-3.0-or-later

'use client';

import { useRef, useState } from 'react';
import { useTranslations } from 'next-intl';
import { useCopy } from '@/hooks/useCopy';
import dynamic from 'next/dynamic';
import { mintPreAuthKeyAction } from '@/lib/actions';
import { parseTagList } from '@/lib/tags';
import { agentPrompt, installCommand } from '@/lib/install';
import { useDialogA11y } from '@/hooks/useDialogA11y';
import { useSecretDialog } from '@/hooks/useSecretDialog';

// The QR code is drawn only after a key has been created, so its
// library is fetched then and not with the devices page. The box keeps
// the code's size meanwhile, so nothing moves when it arrives.
const QRCodeSVG = dynamic(() => import('qrcode.react').then((m) => m.QRCodeSVG), {
 ssr: false,
 loading: () => <div aria-hidden style={{ width: 180, height: 180 }} />,
});

// NewPeerButton wraps the /peers header's"新增節點" button with a
// modal that mints a pre-auth key and shows the connect info once.
// Two stages:
// - 'form' — description + tags + reusable / auto-approve + submit
// - 'result' — controller URL / tenant slug / pre-auth key, each
// with a copy button; Done closes the modal
//
// The plaintext secret is shown ONCE. The controller stores only a
// bcrypt hash, so a user who closes the modal without copying has
// to mint a new key.
export function NewPeerButton({ tenantSlug }: { tenantSlug: string }) {
 const t = useTranslations('peers.newPeer');
 // closed → form → submitting → revealed; see lib/secretDialog.
 const dlg = useSecretDialog<{ secret: string; description: string; singleUse: boolean }>(t('requestFailed'));
 const [description, setDescription] = useState('');
 const [reusable, setReusable] = useState(false);
 const [autoApprove, setAutoApprove] = useState(false);
 const [tags, setTags] = useState('');
 const state = dlg.state;

 // The form starts empty each time the dialog is opened.
 function open() {
 setDescription('');
 setReusable(false);
 setAutoApprove(false);
 setTags('');
 dlg.open();
 }

 function submit() {
 // What the key is goes with the key: the form may be reset before
 // the answer is on the screen.
 const singleUse = !reusable;
 void dlg.submit(async () => {
 const res = await mintPreAuthKeyAction({
 description,
 reusable,
 autoApprove,
 tags: parseTagList(tags),
 });
 return res.ok
 ? { ok: true, result: { secret: res.secret, description: res.description, singleUse } }
 : { ok: false, error: res.error };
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
 tenantSlug={tenantSlug}
 singleUse={state.result.singleUse}
 secret={state.result.secret}
 description={state.result.description}
 onDone={dlg.close}
 />
 ) : (
 <FormView
 description={description}
 reusable={reusable}
 autoApprove={autoApprove}
 tags={tags}
 pending={state.kind === 'submitting'}
 error={state.kind === 'form' ? state.error : null}
 onDescriptionChange={setDescription}
 onTagsChange={setTags}
 onReusableChange={setReusable}
 onAutoApproveChange={setAutoApprove}
 onSubmit={submit}
 onCancel={dlg.close}
 />
 )}
 </Modal>
 )}
 </>
 );
}

// Modal is a tiny centered-dialog primitive — backdrop click + ESC
// close, focus moves to the panel on open. Inlined here because the
// drawer's slide-in pattern is the wrong fit for a transient form;
// extracting a shared Modal *component* is overkill until we have a
// third surface, but the a11y wiring is shared via useDialogA11y.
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
 // Modal is always rendered when mounted (the outer caller gates
 // mount on `open` state) — pass open=true unconditionally here.
 // trapTab keeps tab focus inside the form so users can't drift
 // out to background content.
 useDialogA11y({ open: true, onClose, panelRef, trapTab: true });

 return (
 <div className="fixed inset-0 z-50 flex items-center justify-center">
 <div
 className="absolute inset-0 bg-ink-950/80"
 onClick={onClose}
 />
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
 description,
 reusable,
 autoApprove,
 tags,
 pending,
 error,
 onDescriptionChange,
 onTagsChange,
 onReusableChange,
 onAutoApproveChange,
 onSubmit,
 onCancel,
}: {
 description: string;
 reusable: boolean;
 autoApprove: boolean;
 tags: string;
 pending: boolean;
 error: string | null;
 onDescriptionChange: (v: string) => void;
 onTagsChange: (v: string) => void;
 onReusableChange: (v: boolean) => void;
 onAutoApproveChange: (v: boolean) => void;
 onSubmit: () => void;
 onCancel: () => void;
}) {
 const t = useTranslations('peers.newPeer');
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
 <span className="text-bamboo-100">{t('descriptionLabel')}</span>
 <input
 type="text"
 value={description}
 disabled={pending}
 onChange={(e) => onDescriptionChange(e.target.value)}
 placeholder={t('descriptionPlaceholder')}
 className="w-full rounded border border-bamboo-200/30 bg-ink-950 px-2 py-1.5 text-sm text-bamboo-50 outline-none focus:border-bamboo-300 focus:ring-1 focus:ring-bamboo-300 dark:bg-ink-900 dark:text-bamboo-50"
 />
 </label>

 <label className="block space-y-1 text-sm">
 <span className="text-bamboo-100">{t('tagsLabel')}</span>
 <input
 type="text"
 value={tags}
 disabled={pending}
 onChange={(e) => onTagsChange(e.target.value)}
 placeholder={t('tagsPlaceholder')}
 className="w-full rounded border border-bamboo-200/30 bg-ink-950 px-2 py-1.5 text-sm text-bamboo-50 outline-none focus:border-bamboo-300 focus:ring-1 focus:ring-bamboo-300 dark:bg-ink-900 dark:text-bamboo-50"
 />
 </label>
 <p className="-mt-2 text-xs text-bamboo-200/60">{t('tagsHint')}</p>

 <label className="flex items-center gap-2 text-sm">
 <input
 type="checkbox"
 checked={reusable}
 disabled={pending}
 onChange={(e) => onReusableChange(e.target.checked)}
 />
 <span className="text-bamboo-100">{t('reusableLabel')}</span>
 </label>
 <p className="-mt-2 text-xs text-bamboo-200/60">{t('reusableHint')}</p>

 <label className="flex items-center gap-2 text-sm">
 <input
 type="checkbox"
 checked={autoApprove}
 disabled={pending}
 onChange={(e) => onAutoApproveChange(e.target.checked)}
 />
 <span className="text-bamboo-100">{t('autoApproveLabel')}</span>
 </label>
 <p className="-mt-2 text-xs text-bamboo-200/60">{t('autoApproveHint')}</p>

 {error && (
 <div className="rounded-md border border-red-300 px-3 py-2 text-sm text-red-700 dark:border-red-900/50 dark:text-red-400">
 {t('error')} {error}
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
 disabled={pending}
 className="rounded-full bg-bamboo-50 px-4 py-1.5 text-[13px] font-medium text-ink-950 transition-colors hover:bg-bamboo-100"
 >
 {pending ? t('working') : t('submit')}
 </button>
 </div>
 </form>
 );
}

function ResultView({
 tenantSlug,
 singleUse,
 secret,
 description,
 onDone,
}: {
 tenantSlug: string;
 singleUse: boolean;
 secret: string;
 description: string;
 onDone: () => void;
}) {
 const t = useTranslations('peers.newPeer');
 // window.location.origin is browser-only; this component is
 // 'use client' and only ever renders after the user clicks, so
 // window is available. SSR sees only an empty modal frame.
 const controllerURL = typeof window !== 'undefined' ? window.location.origin : '';

 // QR payload: a small JSON envelope the Apple/Android client
 // can scan to auto-fill its three connection fields. The"type"
 // tag lets the client identify a bamboo config QR vs an
 // arbitrary scan; bumping it (v2) is how we'd add fields
 // without breaking older clients. Stays well under the ~1 KB
 // limit a Version-10 QR comfortably renders at modal size.
 const qrPayload = JSON.stringify({
 type: 'bamboo.config.v1',
 controllerUrl: controllerURL,
 tenantSlug,
 preAuthKey: secret,
 });

 return (
 <div className="space-y-4">
 <p className="text-sm text-bamboo-100">
 {t('resultHint')}
 </p>
 {description && (
 <p className="text-xs text-bamboo-200/60">
 {t('descriptionLabel')}: <span className="font-medium">{description}</span>
 </p>
 )}

 <div className="flex flex-col items-center gap-2 rounded-2xl px-4 py-4 dark:bg-ink-900">
 <div className="rounded-md bg-ink-950 p-2">
 <QRCodeSVG
 value={qrPayload}
 size={180}
 level="M"
 aria-label={t('qrLabel')}
 />
 </div>
 <p className="text-center text-xs text-bamboo-200/60">{t('qrHint')}</p>
 </div>

 <div className="space-y-2">
 <CopyableField label={t('linuxCommand')} value={installCommand(controllerURL, secret)} mono secret />
 <p className="text-xs text-bamboo-200/60">{t('linuxHint')}</p>
 <CopyableField label={t('agentPrompt')} value={agentPrompt(controllerURL, secret, singleUse)} multiline />
 <p className="text-xs text-bamboo-200/60">{t('agentHint')}</p>
 </div>

 <details className="space-y-2 text-sm">
 <summary className="cursor-pointer select-none text-xs uppercase tracking-wide text-bamboo-200/60 hover:text-bamboo-100 dark:text-bamboo-200/40 dark:hover:text-bamboo-100">
 {t('manualFieldsToggle')}
 </summary>
 <div className="space-y-2 pt-2">
 <CopyableField label={t('fields.controllerURL')} value={controllerURL} mono />
 <CopyableField label={t('fields.tenantSlug')} value={tenantSlug} mono />
 <CopyableField label={t('fields.preAuthKey')} value={secret} mono secret />
 </div>
 </details>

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
 multiline,
}: {
 label: string;
 value: string;
 mono?: boolean;
 secret?: boolean;
 multiline?: boolean;
}) {
 const t = useTranslations('peers.newPeer');
 const tc = useTranslations('common');
 const { copied, failed, copy: copyText } = useCopy();
 const copy = () => void copyText(value);

 return (
 <div className="space-y-1">
 <label className="text-xs uppercase tracking-wide text-bamboo-200/60">
 {label}
 </label>
 <div className="flex gap-2">
 {multiline ? (
 <textarea
 value={value}
 rows={6}
 readOnly
 className="flex-1 select-all resize-none rounded border border-bamboo-200/30 bg-ink-900 px-2 py-1.5 font-mono text-xs text-bamboo-50"
 onFocus={(e) => e.target.select()}
 />
 ) : (
 <input
 type="text"
 value={value}
 readOnly
 className={`flex-1 select-all rounded border border-bamboo-200/30 bg-ink-900 px-2 py-1.5 text-xs text-bamboo-50 dark:bg-ink-900 dark:text-bamboo-50 ${
 mono ? 'font-mono' : ''
 } ${secret ? 'tracking-tight' : ''}`}
 onFocus={(e) => e.target.select()}
 />
 )}
 <button
 type="button"
 onClick={copy}
 className="rounded border border-bamboo-200/30 px-2 text-xs text-bamboo-100 hover:bg-zinc-50 dark:text-bamboo-100"
 >
 {copied ? t('copied') : failed ? tc('copyFailed') : t('copy')}
 </button>
 </div>
 </div>
 );
}
