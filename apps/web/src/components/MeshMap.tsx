// SPDX-License-Identifier: AGPL-3.0-or-later

import { useTranslations } from 'next-intl';
import { Link } from '@/i18n/routing';
import type { MapEdge, MeshMapLayout, MapNode } from '@/lib/networkSummary';

// MeshMap draws the network: every device round the mesh, the line to
// it showing how it is reached — directly, through a relay, or not at
// all — and what it does for the others: routes a subnet, is an exit
// node, shares its screen. It is plain SVG rendered on the server; each
// device is a link to its details. The legend under it says the same in
// words, so nothing is told by colour alone.
//
// When devices report their tunnels, the lines are the tunnels
// themselves, pair by pair. Until then (older clients) each device has
// one line to the middle, drawn by what it says of itself.
export function MeshMap({ layout, online, total, edges = [] }: { layout: MeshMapLayout; online: number; total: number; edges?: MapEdge[] }) {
  const t = useTranslations('dashboard.map');
  const { nodes, width, height, cx, cy } = layout;
  const hub = 46;
  return (
    <div>
      <div className="overflow-x-auto">
        <svg viewBox={`0 0 ${width} ${height}`} role="group" aria-label={t('label', { online, total })} className="mx-auto block h-auto w-full min-w-[560px] max-w-[820px]">
          {edges.length > 0 ? (
            edges.map((e) => (
              <Edge
                key={e.key}
                e={e}
                cx={cx}
                cy={cy}
                title={t('edge', {
                  from: e.from,
                  to: e.to,
                  path: t(`state.${e.path}`),
                })}
              />
            ))
          ) : (
            <>
              {nodes.map((n) => (
                <Spoke key={`l-${n.id}`} n={n} cx={cx} cy={cy} hub={hub} />
              ))}
              <circle cx={cx} cy={cy} r={hub} className="fill-ink-950 stroke-accent" strokeWidth="1.5" />
              <circle cx={cx} cy={cy} r={hub - 7} className="fill-accent/10" />
              <text x={cx} y={cy - 2} textAnchor="middle" className="fill-bamboo-50 text-[22px] font-medium tabular-nums">
                {online}
                <tspan className="fill-quiet text-[13px]"> / {total}</tspan>
              </text>
              <text x={cx} y={cy + 16} textAnchor="middle" className="fill-quiet text-[12px]">
                {t('hub')}
              </text>
            </>
          )}
          {nodes.map((n) => (
            <Device key={n.id} n={n} cx={cx} cy={cy} title={t(`state.${n.state}`)} />
          ))}
        </svg>
      </div>
      <ul className="mt-4 flex flex-wrap items-center gap-x-5 gap-y-2 text-xs text-quiet">
        <Key>
          <LineSample className="stroke-accent" />
          {t('state.direct')}
        </Key>
        <Key>
          <LineSample className="stroke-warn" dashed />
          {t('state.relay')}
        </Key>
        <Key>
          <svg viewBox="0 0 12 12" className="h-3 w-3" aria-hidden>
            <circle cx="6" cy="6" r="4" className="fill-none stroke-quiet" strokeWidth="1.5" />
          </svg>
          {t('state.offline')}
        </Key>
        <Key>
          <svg viewBox="0 0 16 16" className="h-4 w-4" aria-hidden>
            <circle cx="8" cy="8" r="6.5" className="fill-none stroke-bamboo-50" strokeWidth="1.2" />
            <circle cx="8" cy="8" r="3" className="fill-bamboo-50" />
          </svg>
          {t('exitNode')}
        </Key>
        <Key>
          <svg viewBox="0 0 16 16" className="h-4 w-4" aria-hidden>
            <rect x="3.5" y="3.5" width="9" height="9" rx="1" transform="rotate(45 8 8)" className="fill-none stroke-bamboo-50" strokeWidth="1.2" />
            <circle cx="8" cy="8" r="2.5" className="fill-bamboo-50" />
          </svg>
          {t('subnet')}
        </Key>
        <Key>
          <svg viewBox="0 0 12 12" className="h-3 w-3" aria-hidden>
            <rect x="1.5" y="2.5" width="9" height="6.5" rx="1" className="fill-none stroke-bamboo-50" strokeWidth="1.3" />
          </svg>
          {t('screen')}
        </Key>
        {layout.hidden > 0 && <li>{t('more', { count: layout.hidden })}</li>}
      </ul>
    </div>
  );
}

// Edge is one tunnel. It bows toward the middle so that tunnels between
// neighbours do not lie on top of the ring of devices, and two tunnels
// crossing the map meet at an angle instead of along each other.
function Edge({ e, cx, cy, title }: { e: MapEdge; cx: number; cy: number; title: string }) {
  const mx = (e.x1 + e.x2) / 2;
  const my = (e.y1 + e.y2) / 2;
  const qx = Math.round((mx + (cx - mx) * 0.45) * 10) / 10;
  const qy = Math.round((my + (cy - my) * 0.45) * 10) / 10;
  const relay = e.path === 'relay';
  return (
    <path
      d={`M${e.x1} ${e.y1}Q${qx} ${qy} ${e.x2} ${e.y2}`}
      fill="none"
      className={relay ? 'stroke-warn' : 'stroke-accent/60'}
      strokeWidth={relay ? 1.6 : 1.3}
      strokeDasharray={relay ? '5 4' : undefined}
      strokeLinecap="round"
    >
      <title>{typeof e.latencyMs === 'number' ? `${title} · ${e.latencyMs} ms` : title}</title>
    </path>
  );
}

function Spoke({ n, cx, cy, hub }: { n: MapNode; cx: number; cy: number; hub: number }) {
  if (n.state === 'offline') return null;
  const dx = n.x - cx;
  const dy = n.y - cy;
  const len = Math.hypot(dx, dy) || 1;
  const x1 = cx + (dx / len) * hub;
  const y1 = cy + (dy / len) * hub;
  const x2 = n.x - (dx / len) * 9;
  const y2 = n.y - (dy / len) * 9;
  const look =
    n.state === 'direct'
      ? { className: 'stroke-accent', width: 1.6, dash: undefined }
      : n.state === 'relay'
        ? { className: 'stroke-warn', width: 1.6, dash: '5 4' }
        : { className: 'stroke-quiet/50', width: 1, dash: undefined };
  return <line x1={x1} y1={y1} x2={x2} y2={y2} className={look.className} strokeWidth={look.width} strokeDasharray={look.dash} strokeLinecap="round" />;
}

function Device({ n, cx, cy, title }: { n: MapNode; cx: number; cy: number; title: string }) {
  const dx = n.x - cx;
  const dy = n.y - cy;
  const len = Math.hypot(dx, dy) || 1;
  // Names run outward, away from the hub, so two neighbours never
  // write over each other.
  const anchor = dx >= 0 ? 'start' : 'end';
  const lx = n.x + (dx >= 0 ? 14 : -14);
  const ly = n.y + (dy / len) * 10 + 4;
  const name = n.label.length > 16 ? `${n.label.slice(0, 15)}…` : n.label;
  const dot =
    n.state === 'offline' ? 'fill-ink-950 stroke-quiet' : n.state === 'relay' ? 'fill-warn stroke-warn' : n.state === 'direct' ? 'fill-accent stroke-accent' : 'fill-bamboo-300 stroke-bamboo-300';
  return (
    <Link href={{ pathname: '/peers', query: { selected: n.id } }} className="group outline-none">
      <title>{[n.label, title, ...n.routes].join(' · ')}</title>
      {/* A press area the size of a finger round a 6-pixel dot — still
 44 pixels across when a phone draws the map at three quarters. */}
      <circle cx={n.x} cy={n.y} r="29" className="fill-transparent" />
      {n.routes.length > 0 && <rect x={n.x - 9} y={n.y - 9} width="18" height="18" rx="2" transform={`rotate(45 ${n.x} ${n.y})`} className="fill-none stroke-bamboo-50" strokeWidth="1.2" />}
      {n.exitNode && <circle cx={n.x} cy={n.y} r="10.5" className="fill-none stroke-bamboo-50" strokeWidth="1.2" />}
      <circle cx={n.x} cy={n.y} r="6" className={`${dot} group-hover:stroke-bamboo-50 group-focus-visible:stroke-bamboo-50`} strokeWidth="1.5" />
      {n.screen && <rect x={n.x - 4.5} y={n.y - 3.25} width="9" height="6.5" rx="1" className="fill-ink-950 stroke-bamboo-50" strokeWidth="1.2" />}
      <text x={lx} y={ly} textAnchor={anchor} className={`text-[12px] group-hover:fill-bamboo-50 ${n.state === 'offline' ? 'fill-quiet' : 'fill-bamboo-100'}`}>
        {name}
      </text>
    </Link>
  );
}

function Key({ children }: { children: React.ReactNode }) {
  return <li className="inline-flex items-center gap-1.5">{children}</li>;
}

function LineSample({ className, dashed }: { className: string; dashed?: boolean }) {
  return (
    <svg viewBox="0 0 22 6" className="h-1.5 w-[22px]" aria-hidden>
      <line x1="1" y1="3" x2="21" y2="3" className={className} strokeWidth="2" strokeLinecap="round" strokeDasharray={dashed ? '5 4' : undefined} />
    </svg>
  );
}
