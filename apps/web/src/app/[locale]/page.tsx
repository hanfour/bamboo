// SPDX-License-Identifier: AGPL-3.0-or-later

import type { ReactNode } from 'react';
import { useTranslations } from 'next-intl';
import { Link } from '@/i18n/routing';
import { fetchActivity, fetchLinks, fetchNetworkHistory, fetchOverview, fetchPeers, fetchPresence, fetchRelays, type ApiOverview, type Relay } from '@/lib/api';
import { directPctSeries, latencySeries, onlineSeries, trafficRateSeries, type Link as PeerLink, type NetworkSample } from '@/lib/links';
import { Sparkline } from '@/components/Sparkline';
import { formatBytes } from '@/lib/bandwidth';
import { mapEdges, meshLayout, summarize, type Attention } from '@/lib/networkSummary';
import { MeshMap } from '@/components/MeshMap';
import type { PresenceEntry } from '@/lib/presence';
import type { ActivityEvent, Peer } from '@/lib/types';
import { ActivityFeed } from '@/components/ActivityFeed';
import { FetchErrorState } from '@/components/FetchErrorState';
import { PresenceHeatmap } from '@/components/PresenceHeatmap';
import { pageTitle } from '@/lib/pageTitle';

// The layout's title template does not reach the page beside it.
export const generateMetadata = async () => ({
  title: { absolute: `${(await pageTitle('dashboard')).title} · bamboo` },
});

export default async function DashboardPage() {
 const [overview, activity, presence, peers, relays, links, history] = await Promise.all([
 fetchOverview(),
 fetchActivity(8),
 fetchPresence(),
 fetchPeers(),
 fetchRelays(),
 fetchLinks(),
 fetchNetworkHistory(24),
 ]);

 // The dashboard's primary signal is the overview card stack; if
 // that fetch fails we surface the auth/network state explicitly
 // rather than rendering zeroed-out cards that look like a healthy
 // empty tenant.
 if (overview.kind !== 'ok') {
 return <FetchErrorState kind={overview.kind} />;
 }
 // The page is about the devices. Without them there is nothing true
 // to draw, so say that instead of drawing an empty network.
 if (peers.kind !== 'ok') {
 return <FetchErrorState kind={peers.kind} />;
 }

 return (
 <Dashboard
 overview={overview.value}
 activity={activity.kind === 'ok' ? activity.value : []}
 presence={presence}
 peers={peers.value.peers}
 // Relays are admin-only; without them the card says so.
 relays={relays.kind === 'ok' ? relays.value : null}
 links={links}
 history={history}
 today={new Date().toISOString().slice(0, 10)}
 />
 );
}

function Dashboard({
 overview,
 activity,
 presence,
 peers,
 relays,
 links,
 history,
 today,
}: {
 overview: ApiOverview;
 activity: ActivityEvent[];
 presence: PresenceEntry[];
 peers: Peer[];
 relays: Relay[] | null;
 links: PeerLink[];
 history: NetworkSample[];
 today: string;
}) {
 const t = useTranslations('dashboard');
 const s = summarize(peers, relays ?? [], overview.recommendationCount, links);
 const layout = meshLayout(peers, 24, 720, 460, links);
 const edges = mapEdges(layout, links);
 const range = (unit: string, digits = 0) => ({ min, max }: { min: number; max: number }) => t('stats.trend', { min: `${min.toFixed(digits)}${unit}`, max: `${max.toFixed(digits)}${unit}` });
 const members = peers.filter((p) => p.approvalStatus === 'approved');

 // What the page is for: one look says what this network is doing —
 // who is on it, how they reach each other, what it routes — and what
 // wants an admin's hand. The numbers, the map and the list all come
 // from summarize(), so they cannot disagree.
 return (
 <div className="space-y-6">
 <header className="space-y-2">
 <h1 className="text-2xl font-medium tracking-tight text-bamboo-50">{t('title')}</h1>
 <p className="max-w-3xl text-sm text-quiet">
 {s.devices.total === 0
 ? t('lead.empty')
 : s.paths.directPct === null
 ? t('lead.plain', { online: s.devices.online, total: s.devices.total })
 : t('lead.paths', { online: s.devices.online, total: s.devices.total, pct: s.paths.directPct })}
 </p>
 </header>

 <section aria-label={t('stats.label')} className="grid grid-cols-2 gap-4 lg:grid-cols-5">
 <Stat label={t('stats.online')} value={`${s.devices.online}`} unit={`/ ${s.devices.total}`} note={t('offlineCount', { count: s.devices.offline })} tone={s.devices.online > 0 ? 'good' : undefined}>
 <Sparkline series={onlineSeries(history)} label={range('')} />
 </Stat>
 <Stat
 label={t('stats.direct')}
 value={s.paths.directPct === null ? '—' : `${s.paths.directPct}`}
 unit={s.paths.directPct === null ? undefined : '%'}
 note={s.paths.known === 0 ? t('stats.noReports') : t('stats.directNote', { direct: s.paths.direct, relay: s.paths.relay })}
 >
 <Sparkline series={directPctSeries(history)} label={range('%')} />
 </Stat>
 <Stat label={t('stats.latency')} value={s.latencyMs === null ? '—' : `${s.latencyMs}`} unit={s.latencyMs === null ? undefined : 'ms'} note={t('stats.latencyNote')}>
 <Sparkline series={latencySeries(history)} label={range(' ms')} />
 </Stat>
 <Stat label={t('stats.traffic')} value={formatBytes(s.traffic.rx + s.traffic.tx)} note={t('stats.trafficNote', { rx: formatBytes(s.traffic.rx), tx: formatBytes(s.traffic.tx) })}>
 <Sparkline series={trafficRateSeries(history)} label={({ min, max }) => t('stats.trend', { min: `${formatBytes(min)}/s`, max: `${formatBytes(max)}/s` })} />
 </Stat>
 <Stat
 label={t('stats.relays')}
 value={relays === null || s.relays.total === 0 ? '—' : `${s.relays.healthy}`}
 unit={relays === null || s.relays.total === 0 ? undefined : `/ ${s.relays.total}`}
 note={relays === null ? t('stats.relaysHidden') : s.relays.total === 0 ? t('stats.relaysNone') : s.relays.down > 0 ? t('stats.relaysDown', { count: s.relays.down }) : t('stats.relaysNote')}
 tone={s.relays.down > 0 ? 'bad' : undefined}
 />
 </section>

 {/* The map needs about 700 pixels to be read. Where the page cannot
 give it that beside the lists, it takes the row and they go under it. */}
 <section className="grid grid-cols-1 gap-4 min-[1400px]:grid-cols-[minmax(0,1fr)_340px]">
 <div className="flex min-w-0 flex-col rounded-2xl bg-ink-900 p-6">
 <CardHead label={t('map.title')}>
 <PillLink href="/peers" primary>{t('managePeers')}</PillLink>
 </CardHead>
 {members.length === 0 ? (
 <p className="py-16 text-center text-sm text-quiet">{t('map.empty')}</p>
 ) : (
 <div className="mt-2 flex flex-1 flex-col justify-center">
 <MeshMap layout={layout} online={s.devices.online} total={s.devices.total} edges={edges} />
 </div>
 )}
 </div>

 <div className="grid min-w-0 gap-4 md:grid-cols-2 min-[1400px]:flex min-[1400px]:flex-col">
 <div className="rounded-2xl bg-ink-900 p-6">
 <CardHead label={t('attention.title')} />
 {s.attention.length === 0 ? (
 <div className="mt-6 flex items-start gap-3">
 <span aria-hidden className="mt-1 inline-block h-2.5 w-2.5 shrink-0 rounded-full bg-accent" />
 <p className="text-sm text-bamboo-100">{t('attention.none')}</p>
 </div>
 ) : (
 <ul className="mt-3 divide-y divide-[#777]/20">
 {s.attention.map((a) => (
 <li key={a.kind}>
 <Link href={attentionHref(a)} className="group flex items-center justify-between gap-3 py-3">
 <span className="flex items-start gap-3">
 <span aria-hidden className={`mt-1.5 inline-block h-2 w-2 shrink-0 rounded-full ${attentionTone(a) === 'bad' ? 'bg-bad' : attentionTone(a) === 'warn' ? 'bg-warn' : 'bg-quiet'}`} />
 <span>
 <span className="block text-sm text-bamboo-50 group-hover:underline group-hover:underline-offset-4">{t(`attention.${a.kind}.title`, { count: a.count })}</span>
 <span className="block text-xs text-quiet">{t(`attention.${a.kind}.hint`)}</span>
 </span>
 </span>
 <Arrow />
 </Link>
 </li>
 ))}
 </ul>
 )}
 </div>
 {s.busiest.length > 0 && (
 <div className="flex-1 rounded-2xl bg-ink-900 p-6">
 <CardHead label={t('busiest.title')} />
 <ol className="mt-3 space-y-3">
 {s.busiest.map((b) => (
 <li key={b.id}>
 <Link href={{ pathname: '/peers', query: { selected: b.id } }} className="group -my-1.5 block py-1.5">
 <span className="flex items-baseline justify-between gap-3 text-sm">
 <span className="truncate text-bamboo-50 group-hover:underline group-hover:underline-offset-4">{b.hostname}</span>
 <span className="shrink-0 font-mono text-xs tabular-nums text-quiet">{formatBytes(b.bytes)}</span>
 </span>
 <span aria-hidden className="mt-1.5 block h-1 overflow-hidden rounded-full bg-[#777]/20">
 <span className="block h-full rounded-full bg-accent" style={{ width: `${Math.max(2, Math.round((b.bytes / s.busiest[0].bytes) * 100))}%` }} />
 </span>
 </Link>
 </li>
 ))}
 </ol>
 </div>
 )}
 </div>
 </section>

 <section aria-label={t('does.label')} className="grid gap-4 sm:grid-cols-2 xl:grid-cols-4">
 <Does href="/peers" title={t('does.routes.title')} value={s.routes.inEffect} note={s.routes.inEffect === 0 ? t('does.routes.none') : t('does.routes.note', { routers: s.routes.routers })} icon={<IconRoute />} />
 <Does href="/peers" title={t('does.exit.title')} value={s.exitNodes.approved} note={s.exitNodes.approved === 0 ? t('does.exit.none') : t('does.exit.note', { count: s.exitNodes.inUseBy })} icon={<IconExit />} />
 <Does href="/peers" title={t('does.screens.title')} value={s.screens} note={s.screens === 0 ? t('does.screens.none') : t('does.screens.note')} icon={<IconScreen />} />
 <Does href="/acl" title={t('does.policy.title')} value={t('policyRevisionValue', { revision: overview.policyRevision })} note={overview.recommendationCount > 0 ? t('does.policy.recs', { count: overview.recommendationCount }) : t('does.policy.note')} icon={<TileShield />} />
 </section>

 {/* A year of empty squares says nothing. Until a device has been
 connected long enough to record, one line says so. */}
 {presence.length > 0 ? (
 <Card>
 <PresenceHeatmap entries={presence} peers={members.map((p) => ({ id: p.id, hostname: p.hostname }))} today={today} />
 </Card>
 ) : (
 <Card>
 <h2 className="text-[13px] text-quiet">{t('presence.title')}</h2>
 <p className="mt-2 text-sm text-bamboo-100">{t('presenceEmpty')}</p>
 </Card>
 )}

 <Card>
 <h2 className="mb-4 text-[13px] text-quiet">{t('recentActivity')}</h2>
 <ActivityFeed events={activity} names={Object.fromEntries(peers.map((p) => [p.id, p.hostname]))} />
 </Card>
 </div>
 );
}

function attentionHref(a: Attention) {
 switch (a.kind) {
 case 'relaysDown':
 return '/relays' as const;
 case 'recommendations':
 return '/acl' as const;
 case 'routesAwaiting':
 case 'exitNodesAwaiting':
 return { pathname: '/peers' as const, query: { selected: a.peerId } };
 default:
 return '/peers' as const;
 }
}

function attentionTone(a: Attention): 'bad' | 'warn' | 'quiet' {
 if (a.kind === 'relaysDown') return 'bad';
 if (a.kind === 'offlineDevices' || a.kind === 'outdatedClients') return 'quiet';
 return 'warn';
}

function Stat({ label, value, unit, note, tone, children }: { label: string; value: string; unit?: string; note: string; tone?: 'good' | 'bad'; children?: React.ReactNode }) {
 return (
 <div className="rounded-2xl bg-ink-900 p-5">
 <div className="flex items-center gap-2 text-[13px] text-quiet">
 {tone && <span aria-hidden className={`inline-block h-2 w-2 rounded-full ${tone === 'good' ? 'bg-accent' : 'bg-bad'}`} />}
 {label}
 </div>
 <div className="mt-3 flex items-baseline gap-1.5">
 <span className="text-3xl font-medium tabular-nums tracking-tight text-bamboo-50">{value}</span>
 {unit && <span className="text-sm tabular-nums text-quiet">{unit}</span>}
 </div>
 <p className={`mt-2 text-xs ${tone === 'bad' ? 'text-bad' : 'text-quiet'}`}>{note}</p>
 {children}
 </div>
 );
}

function Does({ href, title, value, note, icon }: { href: '/peers' | '/acl'; title: string; value: number | string; note: string; icon: ReactNode }) {
 return (
 <Link href={href} className="group flex flex-col gap-5 rounded-2xl bg-ink-900 p-5 transition-colors hover:bg-ink-850">
 <div className="flex items-start justify-between text-bamboo-50">
 {icon}
 <Arrow />
 </div>
 <div>
 <div className="text-[13px] text-quiet">{title}</div>
 <div className="mt-1 text-2xl font-medium tabular-nums tracking-tight text-bamboo-50">{value}</div>
 <div className="mt-1 text-xs text-quiet">{note}</div>
 </div>
 </Link>
 );
}

function Arrow() {
 return (
 <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" strokeLinejoin="round" className="h-4 w-4 shrink-0 text-quiet transition-colors group-hover:text-bamboo-50" aria-hidden>
 <path d="M7 17L17 7" />
 <path d="M8 7h9v9" />
 </svg>
 );
}

const iconProps = { viewBox: '0 0 24 24', fill: 'none', stroke: 'currentColor', strokeWidth: 1.5, strokeLinecap: 'round' as const, strokeLinejoin: 'round' as const, className: 'h-6 w-6', 'aria-hidden': true };

function IconRoute() {
 return (
 <svg {...iconProps}>
 <circle cx="6" cy="6" r="2.5" />
 <circle cx="18" cy="18" r="2.5" />
 <path d="M8.5 6H14a3 3 0 0 1 0 6h-4a3 3 0 0 0 0 6h5.5" />
 </svg>
 );
}

function IconExit() {
 return (
 <svg {...iconProps}>
 <circle cx="12" cy="12" r="9" />
 <path d="M3 12h18M12 3a14 14 0 0 1 0 18M12 3a14 14 0 0 0 0 18" />
 </svg>
 );
}

function IconScreen() {
 return (
 <svg {...iconProps}>
 <rect x="3" y="4" width="18" height="12" rx="2" />
 <path d="M8 20h8M12 16v4" />
 </svg>
 );
}

function Card({ children }: { children: ReactNode }) {
 return <div className="rounded-2xl bg-ink-900 p-6">{children}</div>;
}

function CardHead({ label, children }: { label: string; children?: ReactNode }) {
 return (
 <div className="flex min-h-8 items-center justify-between gap-3">
 <h2 className="text-[13px] text-quiet">{label}</h2>
 {children}
 </div>
 );
}

function PillLink({ href, primary, children }: { href: '/peers' | '/acl'; primary?: boolean; children: ReactNode }) {
 return (
 <Link
 href={href}
 className={[
 'inline-flex h-8 items-center rounded-full px-4 text-[13px] font-medium transition-colors',
 primary
 ? 'bg-bamboo-50 text-ink-950 hover:bg-bamboo-100'
 : 'bg-[#777]/20 text-bamboo-50 hover:bg-[#777]/30',
 ].join(' ')}
 >
 {children}
 </Link>
 );
}

function Tile({
 href,
 title,
 desc,
 icon,
}: {
 href: '/peers' | '/users' | '/acl' | '/dns';
 title: string;
 desc: string;
 icon: ReactNode;
}) {
 return (
 <Link
 href={href}
 className="group flex flex-col gap-6 rounded-2xl bg-ink-900 p-5 transition-colors hover:bg-ink-850"
 >
 <div className="flex items-start justify-between text-bamboo-50">
 {icon}
 <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" strokeLinejoin="round" className="h-4 w-4 text-quiet transition-colors group-hover:text-bamboo-50" aria-hidden>
 <path d="M7 17L17 7" />
 <path d="M8 7h9v9" />
 </svg>
 </div>
 <div className="space-y-1">
 <div className="text-[15px] font-medium text-bamboo-50">{title}</div>
 <div className="text-[13px] leading-5 text-quiet">{desc}</div>
 </div>
 </Link>
 );
}

const ICON = { viewBox: '0 0 24 24', fill: 'none', stroke: 'currentColor', strokeWidth: 1.5, strokeLinecap: 'round', strokeLinejoin: 'round', className: 'h-6 w-6', 'aria-hidden': true } as const;
function TileServer() {
 return (<svg {...ICON}><rect x="3" y="4" width="18" height="7" rx="2" /><rect x="3" y="13" width="18" height="7" rx="2" /><path d="M7 7.5h.01M7 16.5h.01" /></svg>);
}
function TileUsers() {
 return (<svg {...ICON}><circle cx="9" cy="8" r="3.5" /><path d="M2.5 20c.6-3.4 3.2-5.5 6.5-5.5s5.9 2.1 6.5 5.5" /><path d="M16 4.7a3.5 3.5 0 0 1 0 6.6M18 14.8c1.9.7 3.2 2.4 3.6 5.2" /></svg>);
}
function TileShield() {
 return (<svg {...ICON}><path d="M12 3l7.5 3v5.5c0 4.5-3.1 8.2-7.5 9.5-4.4-1.3-7.5-5-7.5-9.5V6z" /></svg>);
}
function TileGlobe() {
 return (<svg {...ICON}><circle cx="12" cy="12" r="9" /><path d="M3 12h18M12 3c2.5 2.7 3.8 5.7 3.8 9S14.5 18.3 12 21c-2.5-2.7-3.8-5.7-3.8-9S9.5 5.7 12 3z" /></svg>);
}
