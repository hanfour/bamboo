// SPDX-License-Identifier: AGPL-3.0-or-later

'use client';

import { useState } from 'react';
import { useTranslations } from 'next-intl';
import type { Peer } from '@/lib/types';
import { PeerRowMenu } from './PeerRowMenu';
import { effectiveRoutes } from '@/lib/networkSummary';
import { osName } from '@/lib/os';

type Props = {
 peers: Peer[];
 // latestClientVersion is the tenant's controller view of the newest
 // stable client release, threaded in once at the page level so every
 // row compares against the same value. Absent (undefined) when the
 // release-feed poller is disabled or stale — both states surface as
 // "no badge anywhere" in the cell.
 latestClientVersion?: string;
 selectedId?: string;
 onSelect: (id: string) => void;
};

// PeerTable renders the tenant's peer list as a borderless table on
// the black page, after the Cursor plugins table (2026-10-24):
//
// - No outer card border. Hairlines between rows carry the structure.
// - 12px grey column heads, 13px rows, an icon tile before each name.
// - The selected row gets the #111 surface fill.
// - DNS-name column lives between hostname and IP. The full
// resolvable form (`<peerDnsName>.bamboo`) renders mono with
// the `.bamboo` suffix dimmed so the eye lands on the label.
// - Tags are borderless ghost text — Tailscale-style underlined
// chips would compete with row hover, and Muji-leaning means
// less chrome.
export function PeerTable({ peers, latestClientVersion, selectedId, onSelect }: Props) {
 const t = useTranslations('peers');
 const [expandedId, setExpandedId] = useState<string | null>(null);

 if (peers.length === 0) {
 return (
 <p className="rounded-2xl border border-dashed border-[#777]/30 p-12 text-center text-[13px] text-quiet">
 {t('empty')}
 </p>
 );
 }

 return (
 // -mx-6 sm:mx-0 lets the table edge-to-edge on phones so the
 // horizontal scrollbar overlay isn't clipped by the page
 // padding. min-w-[860px] keeps columns at readable widths;
 // pinching/scrolling the table beats fortune-cookie wrapping.
 <>
 {/* On a phone a ten-column table is a strip to drag sideways. The
 same devices as cards: what it is, whether it is up, how it is
 reached. Everything else is one tap away in the drawer. */}
 <ul className="space-y-2 sm:hidden">
 {peers.map((p) => (
 <li key={p.id} className="relative">
 <button
 type="button"
 data-device-card
 onClick={() => onSelect(p.id)}
 aria-pressed={p.id === selectedId}
 className={[
 'flex w-full items-start gap-3 rounded-2xl p-4 pr-12 text-left transition-colors',
 p.id === selectedId ? 'bg-ink-850' : 'bg-ink-900',
 ].join(' ')}
 >
 <OsTile os={p.os} />
 <span className="min-w-0 flex-1">
 <span className="flex items-center justify-between gap-3">
 <span className="truncate text-sm font-medium text-bamboo-50">{p.hostname}</span>
 <StatusBadge status={p.status} label={t(`status.${p.status}`)} />
 </span>
 <span className="mt-0.5 block truncate font-mono text-xs text-quiet">{p.ip}</span>
 <span className="mt-2 flex flex-wrap items-center gap-x-3 gap-y-1.5">
 <ConnectionCell peer={p} direct={t('path.direct')} relay={t('path.relay')} inline />
 <RoleCell
 peer={p}
 quietWhenEmpty
 labels={{ exit: t('role.exitNode'), subnet: (count) => t('role.subnet', { count }) }}
 />
 </span>
 </span>
 </button>
 <span className="absolute right-1 top-2">
 <PeerRowMenu peer={p} />
 </span>
 </li>
 ))}
 </ul>
 <div className="hidden overflow-x-auto sm:block">
 <table className="w-full min-w-[920px] text-[13px]">
 <thead className="border-b border-[#777]/20 text-left text-xs font-medium text-quiet">
 <tr>
 <th className="px-3 py-3 font-medium">{t('columns.hostname')}</th>
 <th className="px-3 py-3 font-medium">{t('columns.ip')}</th>
 <th className="px-3 py-3 font-medium">{t('columns.connection')}</th>
 <th className="px-3 py-3 font-medium">{t('columns.role')}</th>
 <th className="px-3 py-3 font-medium">{t('columns.owner')}</th>
 <th className="px-3 py-3 font-medium">{t('columns.tags')}</th>
 <th className="hidden px-3 py-3 font-medium lg:table-cell">
 {t('columns.clientVersion')}
 </th>
 <th className="px-3 py-3 font-medium">{t('columns.status')}</th>
 <th className="px-3 py-3 font-medium">{t('columns.lastSeen')}</th>
 <th className="w-10 px-3 py-3 font-medium" aria-label={t('columns.actions')} />
 </tr>
 </thead>
 <tbody className="divide-y divide-[#777]/20">
 {peers.map((p) => {
 const isSelected = p.id === selectedId;
 const isExpanded = expandedId === p.id;
 return (
 <tr
 key={p.id}
 onClick={() => onSelect(p.id)}
 onKeyDown={(e) => {
 if (e.key === 'Enter' || e.key === ' ') {
 e.preventDefault();
 onSelect(p.id);
 }
 }}
 tabIndex={0}
 role="button"
 aria-pressed={isSelected}
 className={[
 'relative cursor-pointer text-bamboo-100/90 transition-colors focus:outline-none focus-visible:ring-1 focus-visible:ring-bamboo-400',
 isSelected ? 'bg-ink-900 text-bamboo-50' : 'hover:bg-ink-900/60',
 ].join(' ')}
 >
 <td className="px-3 py-3 align-middle font-medium text-bamboo-50">
 <span className="flex items-center gap-3">
 <OsTile os={p.os} />
 {/* A name has a limit here: a long one is cut with "…" (the
 whole name is in the title and in the drawer) so it cannot
 push Status and the row menu off the screen. */}
 <span className="min-w-0">
 <span className="block max-w-[11rem] truncate" title={p.hostname}>
 {p.hostname}
 </span>
 {/* The name other devices type to reach it, under the name
 people call it — one column instead of two that mostly
 repeat each other. */}
 <DnsNameCell name={p.peerDnsName} />
 </span>
 </span>
 </td>
 <td className="px-3 py-3 align-middle">
 <AddressCell
 peer={p}
 expanded={isExpanded}
 onToggle={(e) => {
 e.stopPropagation();
 setExpandedId((curr) => (curr === p.id ? null : p.id));
 }}
 />
 </td>
 <td className="px-3 py-3 align-middle">
 <ConnectionCell peer={p} direct={t('path.direct')} relay={t('path.relay')} />
 </td>
 <td className="px-3 py-3 align-middle">
 <RoleCell
 peer={p}
 labels={{ exit: t('role.exitNode'), subnet: (count) => t('role.subnet', { count }) }}
 />
 </td>
 <td className="px-3 py-3 align-middle text-xs">
 {p.ownerEmail ? (
 <span title={p.ownerEmail} className="truncate text-bamboo-100/80">
 {p.ownerDisplayName || p.ownerEmail}
 </span>
 ) : (
 <span className="text-quiet" title={t('ownerUnknown')}>
 {t('ownerUnknown')}
 </span>
 )}
 </td>
 <td className="px-3 py-3 align-middle">
 <div className="flex flex-wrap gap-1.5">
 {p.tags.map((tag) => (
 <span
 key={tag}
 className="text-xs text-quiet"
 >
 #{tag}
 </span>
 ))}
 </div>
 </td>
 <td className="hidden px-3 py-3 align-middle lg:table-cell">
 <ClientVersionCell
 version={p.clientVersion}
 latest={latestClientVersion}
 upgradeAvailable={p.upgradeAvailable}
 />
 </td>
 <td className="px-3 py-3 align-middle">
 <StatusBadge status={p.status} label={t(`status.${p.status}`)} />
 {p.screenSharing && p.status === 'online' && (
 <ScreenLink ip={p.ip} label={t('screen.open')} hint={t('screen.hint')} />
 )}
 </td>
 {/* "12s ago" on the server is "13s ago" in the browser. Without
 this React treats the difference as a failed hydration and
 renders the whole page again on the client. */}
 <td suppressHydrationWarning className="px-3 py-3 align-middle text-xs text-quiet">
 {p.lastSeenAt ? formatRelative(p.lastSeenAt) : '—'}
 </td>
 <td className="px-3 py-3 text-right align-middle">
 <PeerRowMenu peer={p} />
 </td>
 </tr>
 );
 })}
 </tbody>
 </table>
 </div>
 </>
 );
}

// DnsNameCell renders `<label>.bamboo` with the suffix dimmed so
// the eye lands on the user-meaningful label. Empty when the peer
// hasn't been auto-slugged yet (legacy row); the cell renders an
// em-dash placeholder so columns stay aligned.
function DnsNameCell({ name }: { name: string | undefined }) {
 if (!name) {
 return null;
 }
 return (
 <span
 className="block max-w-[11rem] truncate whitespace-nowrap font-mono text-xs font-normal"
 title={`${name}.bamboo`}
 >
 <span className="text-bamboo-100">{name}</span>
 <span className="text-quiet">.bamboo</span>
 </span>
 );
}

// ClientVersionCell renders the peer's reported client version with
// an optional amber upgrade hint. Three visual states:
//   1. version absent     — em-dash placeholder ('peers.noVersion'),
//                           same vocabulary as DnsNameCell's empty
//                           legacy-row state. Happens for very-old
//                           peers that registered before the
//                           clientVersion column existed.
//   2. up-to-date / ahead — mono version string, no glyph. Implicit
//                           "you're fine"; absence of the amber arrow
//                           is the affordance.
//   3. upgrade available  — version + amber "↑ <latest>" inline glyph
//                           and a tooltip rendering the ICU template.
//                           Amber-300 chosen over red so the surface
//                           reads as advisory, not failure (a slightly
//                           old client still works).
//
// The column is hidden below lg via Tailwind's hidden lg:table-cell on
// the <th> and <td> to keep the min-w-[860px] horizontal scroll from
// growing on narrow viewports.
function ClientVersionCell({
 version,
 latest,
 upgradeAvailable,
}: {
 version?: string;
 latest?: string;
 upgradeAvailable?: boolean;
}) {
 const t = useTranslations('peers');
 if (!version) {
 return <span className="text-quiet">{t('noVersion')}</span>;
 }
 if (!upgradeAvailable || !latest) {
 return <span className="font-mono text-xs">{version}</span>;
 }
 return (
 <span className="font-mono text-xs">
  {version}{' '}
  {/* On a line of its own, whole: left to wrap it broke into three
      lines ("0.1.14", "↑", "0.1.29") and made every row taller. */}
  <span
   className="block whitespace-nowrap text-warn"
   aria-label={t('upgradeAvailable', { current: version, latest })}
  >
   ↑ {latest}
  </span>
 </span>
 );
}

// AddressCell — IP + chevron disclosure that reveals the WG pubkey
// and short peer id. Same shape as the prior version; just the
// theme colors were shifted.
function AddressCell({
 peer,
 expanded,
 onToggle,
}: {
 peer: Peer;
 expanded: boolean;
 onToggle: (e: React.MouseEvent | React.KeyboardEvent) => void;
}) {
 const hasDetails = Boolean(peer.wireguardPublicKey);
 return (
 <div className="flex items-start gap-1">
 <div className="min-w-0 flex-1">
 <div className="font-mono text-xs text-bamboo-100/90">{peer.ip}</div>
 {peer.ip6 && (
  <div
   aria-label="IPv6 address"
   className="hidden font-mono text-xs text-quiet lg:block"
  >
   {peer.ip6}
  </div>
 )}
 {expanded && hasDetails && (
 <dl className="mt-1.5 space-y-1 text-xs text-quiet">
 <div>
 <dt className="tracking-wide text-quiet">ID</dt>
 <dd className="font-mono text-bamboo-100/80">
 {peer.id.slice(0, 8)}
 </dd>
 </div>
 <div>
 <dt className="tracking-wide text-quiet">Public key</dt>
 <dd className="break-all font-mono text-bamboo-100/80">
 {peer.wireguardPublicKey}
 </dd>
 </div>
 </dl>
 )}
 </div>
 {hasDetails && (
 <button
 type="button"
 onClick={onToggle}
 onKeyDown={(e) => {
 if (e.key === 'Enter' || e.key === ' ') {
 e.stopPropagation();
 }
 }}
 aria-label="Toggle address details"
 aria-expanded={expanded}
 className="mt-0.5 inline-flex h-5 w-5 shrink-0 items-center justify-center rounded text-quiet transition-colors hover:bg-ink-800 hover:text-bamboo-50 focus:outline-none focus-visible:ring-1 focus-visible:ring-bamboo-400"
 >
 <svg
 viewBox="0 0 24 24"
 fill="none"
 stroke="currentColor"
 strokeWidth="1.5"
 strokeLinecap="round"
 strokeLinejoin="round"
 aria-hidden
 className={`h-3.5 w-3.5 transition-transform ${expanded ? 'rotate-180' : ''}`}
 >
 <path d="m6 9 6 6 6-6" />
 </svg>
 </button>
 )}
 </div>
 );
}

function StatusBadge({ status, label }: { status: Peer['status']; label: string }) {
 const dot = {
 online: 'bg-accent',
 offline: 'bg-bamboo-200/30',
 disabled: 'border border-bamboo-200/40 bg-transparent',
 }[status];
 return (
 <span className="inline-flex items-center gap-2 whitespace-nowrap text-xs text-bamboo-100/80">
 <span aria-hidden className={`h-1.5 w-1.5 rounded-full ${dot}`} />
 {label}
 </span>
 );
}

// ConnectionCell says how the device reaches the others and how long a
// round trip takes: the two things that decide whether the network
// feels fast. A direct path is the normal case and reads quietly; a
// relayed one is marked, because it is the one to look into.
function ConnectionCell({ peer, direct, relay, inline = false }: { peer: Peer; direct: string; relay: string; inline?: boolean }) {
 const known = peer.status === 'online' && (peer.connectionPath === 'direct' || peer.connectionPath === 'relay');
 if (!known) return inline ? null : <span className="text-quiet">—</span>;
 const viaRelay = peer.connectionPath === 'relay';
 return (
 <span className={`whitespace-nowrap text-xs ${inline ? 'inline-flex items-center gap-2' : 'block'}`}>
 <span className={`inline-flex items-center gap-1.5 ${viaRelay ? 'text-warn' : 'text-bamboo-100'}`}>
 <svg viewBox="0 0 16 8" className="h-2 w-4" aria-hidden>
 <line x1="1" y1="4" x2="15" y2="4" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeDasharray={viaRelay ? '3 3' : undefined} />
 </svg>
 {viaRelay ? relay : direct}
 </span>
 {typeof peer.connectionLatencyMs === 'number' && (
 <span className={`font-mono tabular-nums text-quiet ${inline ? '' : 'mt-0.5 block'}`}>{peer.connectionLatencyMs} ms</span>
 )}
 </span>
 );
}

// RoleCell lists what the device does for the others. Only what is in
// effect: a route counts once it is advertised and approved, an exit
// node once approved — what merely waits is in the drawer. A shared
// screen is not listed here: its link sits beside the status.
function RoleCell({
 peer,
 labels,
 quietWhenEmpty = false,
}: {
 peer: Peer;
 quietWhenEmpty?: boolean;
 labels: { exit: string; subnet: (count: number) => string };
}) {
 const routes = effectiveRoutes(peer);
 const roles: { key: string; label: string; title?: string }[] = [];
 if (peer.exitNodeApproved) roles.push({ key: 'exit', label: labels.exit });
 if (routes.length > 0) roles.push({ key: 'subnet', label: labels.subnet(routes.length), title: routes.join(', ') });
 if (roles.length === 0) return quietWhenEmpty ? null : <span className="text-quiet">—</span>;
 return (
 <span className="flex flex-wrap gap-1.5">
 {roles.map((r) => (
 <span key={r.key} title={r.title} className="whitespace-nowrap rounded-md bg-ink-800 px-1.5 py-0.5 text-xs text-bamboo-100">
 {r.label}
 </span>
 ))}
 </span>
 );
}


// ScreenLink opens the viewer the device itself serves on its mesh
// address. The session runs browser to device inside the mesh, so
// it works from a computer that is on the mesh and nowhere else; the
// controller is not in the path.
export function screenUrl(ip: string): string {
 const host = ip.includes(':') ? `[${ip}]` : ip;
 return `http://${host}:54111/`;
}

function ScreenLink({ ip, label, hint }: { ip: string; label: string; hint: string }) {
 return (
 <a
 href={screenUrl(ip)}
 target="_blank"
 rel="noreferrer noopener"
 title={hint}
 onClick={(e) => e.stopPropagation()}
 className="ml-3 inline-flex items-center gap-1 rounded-full border border-bamboo-200/20 px-2 py-0.5 text-xs text-bamboo-100/80 hover:border-bamboo-200/50 hover:text-bamboo-100"
 >
 <svg aria-hidden viewBox="0 0 24 24" className="h-3 w-3" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round">
 <rect x="3" y="4" width="18" height="12" rx="2" />
 <path d="M8 20h8M12 16v4" />
 </svg>
 {label}
 </a>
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


// OsTile is the rounded icon square before a hostname, as on the Cursor
// plugins table. The glyph hints at the operating system.
function OsTile({ os }: { os: string }) {
 const kind = os.toLowerCase();
 const common = {
 viewBox: '0 0 24 24',
 fill: 'none',
 stroke: 'currentColor',
 strokeWidth: 1.5,
 strokeLinecap: 'round',
 strokeLinejoin: 'round',
 className: 'h-[18px] w-[18px]',
 'aria-hidden': true,
 } as const;
 let glyph;
 if (kind === 'ios' || kind === 'android') {
 glyph = (
 <svg {...common}>
 <rect x="7" y="2.5" width="10" height="19" rx="2.5" />
 <path d="M11 18.5h2" />
 </svg>
 );
 } else if (kind === 'darwin') {
 glyph = (
 <svg {...common}>
 <path d="M4 6a2 2 0 0 1 2-2h12a2 2 0 0 1 2 2v9H4z" />
 <path d="M2 18.5h20" />
 </svg>
 );
 } else if (kind === 'windows') {
 glyph = (
 <svg {...common}>
 <rect x="3" y="4" width="18" height="12" rx="2" />
 <path d="M8 20h8M12 16v4" />
 </svg>
 );
 } else if (kind === 'linux') {
 glyph = (
 <svg {...common}>
 <rect x="3" y="4" width="18" height="16" rx="2" />
 <path d="M7 10l3 2.5L7 15M12 15h5" />
 </svg>
 );
 } else {
 glyph = (
 <svg {...common}>
 <rect x="3" y="4" width="18" height="7" rx="2" />
 <rect x="3" y="13" width="18" height="7" rx="2" />
 </svg>
 );
 }
 return (
 <span title={osName(os)} className="flex h-8 w-8 shrink-0 items-center justify-center rounded-lg bg-ink-800 text-bamboo-100">
 {glyph}
 <span className="sr-only">{osName(os)}</span>
 </span>
 );
}
