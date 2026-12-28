// SPDX-License-Identifier: AGPL-3.0-or-later

'use client';

import { useState } from 'react';
import { useAction } from '@/hooks/useAction';
import { useTranslations } from 'next-intl';
import type { Peer } from '@/lib/types';
import { approvePeerAction, rejectPeerAction } from '@/lib/actions';
import { osName } from '@/lib/os';

// PendingPeersList renders the device-approval queue (issue #133) at
// the top of /peers. Visual contract:
//
// - Section sits above the main PeerTable, framed by an `ink-700`
//   hairline so admins read it as a distinct surface — but no
//   filled accent. The bamboo cream stripe on the left (same accent
//   the Sidebar active item uses) is the sole color cue.
// - Each row carries the hostname + dns-name + os + owner + when-
//   requested. Right side: Approve (primary) + Reject (ghost).
//   Per-row spinner during the in-flight transition; row-level
//   error message inline if the server action returns ok:false.
// - No table — rows are flex containers. The pending queue is
//   inherently low-density (admins shouldn't see >10 pending peers
//   in normal operation; if they do, that's a sign of a CI key
//   that should be auto-approve).
export function PendingPeersList({ peers }: { peers: Peer[] }) {
  const t = useTranslations('peers.pending');

  return (
    <section className="space-y-3">
      <header className="flex items-baseline justify-between">
        <h2 className="text-xs font-medium uppercase tracking-wide text-quiet">
          {t('title', { count: peers.length })}
        </h2>
        <span className="text-xs text-quiet">{t('subtitle')}</span>
      </header>
      <div className="overflow-hidden rounded-2xl bg-ink-900">
        {peers.map((peer, idx) => (
          <PendingPeerRow
            key={peer.id}
            peer={peer}
            isLast={idx === peers.length - 1}
          />
        ))}
      </div>
    </section>
  );
}

function PendingPeerRow({ peer, isLast }: { peer: Peer; isLast: boolean }) {
  const t = useTranslations('peers.pending');
  const tc = useTranslations('common');
  // Which of the two is running is part of the state, so each button
  // shows its own progress; see lib/action.
  const act = useAction<'approve' | 'reject'>(tc('requestFailed'));
  const { error, running } = act;
  const isPending = running !== null;
  // Rejecting takes the device off this list for good, so it asks once.
  const [confirmReject, setConfirmReject] = useState(false);

  const submit = (verb: 'approve' | 'reject') => {
    setConfirmReject(false);
    void act.run(verb, () => (verb === 'approve' ? approvePeerAction : rejectPeerAction)(peer.id));
  };

  // 2px bamboo-400 left stripe — same affordance the sidebar active
  // item uses, signaling "this row needs attention".
  return (
    <div
      className={[
        'relative flex flex-wrap items-center gap-4 bg-ink-900/50 px-5 py-4',
        'before:absolute before:inset-y-2 before:left-0 before:w-0.5 before:rounded-full before:bg-warn',
        !isLast && 'border-b border-ink-800',
      ]
        .filter(Boolean)
        .join(' ')}
    >
      <div className="min-w-[14rem] flex-1 space-y-1">
        <div className="flex flex-wrap items-baseline gap-x-3">
          <span className="font-medium text-bamboo-50">{peer.hostname}</span>
          {peer.peerDnsName && (
            <span className="font-mono text-xs">
              <span className="text-bamboo-200/80">{peer.peerDnsName}</span>
              <span className="text-quiet">.bamboo</span>
            </span>
          )}
        </div>
        <div className="flex flex-wrap gap-x-4 gap-y-1 text-xs text-quiet">
          <span>{osName(peer.os)}</span>
          <span className="font-mono">{peer.ip}</span>
          {peer.ownerEmail && (
            <span title={peer.ownerEmail}>
              {t('requestedBy', {
                actor: peer.ownerDisplayName || peer.ownerEmail,
              })}
            </span>
          )}
          {/* suppressHydrationWarning: the SSR pass and the client
              hydration tick are seconds apart, so "8s ago" on the
              server can hydrate as "9s ago" on the client. The diff
              is cosmetic; suppressing avoids the noisy console while
              keeping the same render path. */}
          <span suppressHydrationWarning>
            {t('registered', { when: formatRelative(peer.createdAt) })}
          </span>
        </div>
        {error && (
          <p className="text-xs text-bad" role="alert">
            {error}
          </p>
        )}
      </div>
      <div className="flex shrink-0 items-center gap-2">
        <button
          type="button"
          onClick={() => (confirmReject ? submit('reject') : setConfirmReject(true))}
          onBlur={() => setConfirmReject(false)}
          disabled={isPending}
          className="rounded-full bg-[#777]/20 px-3 py-1.5 text-xs text-bamboo-200/80 transition-colors hover:bg-[#777]/30 hover:text-bamboo-50 focus:outline-none focus-visible:ring-1 focus-visible:ring-bamboo-400 disabled:cursor-not-allowed disabled:opacity-50"
        >
          {running === 'reject' ? t('working') : confirmReject ? t('rejectConfirm') : t('reject')}
        </button>
        <button
          type="button"
          onClick={() => submit('approve')}
          disabled={isPending}
          className="rounded-full bg-bamboo-50 px-4 py-1.5 text-xs font-medium text-ink-950 transition-colors hover:bg-bamboo-100 focus:outline-none focus-visible:ring-1 focus-visible:ring-bamboo-400 disabled:cursor-not-allowed disabled:opacity-50"
        >
          {running === 'approve' ? t('working') : t('approve')}
        </button>
      </div>
    </div>
  );
}

function formatRelative(iso: string): string {
  const ms = Date.now() - new Date(iso).getTime();
  const s = Math.round(ms / 1000);
  if (s < 60) return `${s}s ago`;
  if (s < 3600) return `${Math.round(s / 60)}m ago`;
  if (s < 86_400) return `${Math.round(s / 3600)}h ago`;
  return `${Math.round(s / 86_400)}d ago`;
}
