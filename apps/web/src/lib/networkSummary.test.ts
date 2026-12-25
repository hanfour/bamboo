// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, expect, it } from 'vitest';
import { mapEdges, meshLayout, summarize } from './networkSummary';
import type { Peer } from './types';

let n = 0;
function peer(over: Partial<Peer> = {}): Peer {
  n += 1;
  return {
    id: `p${n}`,
    tenantId: 't',
    hostname: `host-${n}`,
    ip: `100.64.0.${n}`,
    tags: [],
    os: 'linux',
    clientVersion: '0.1.14',
    status: 'online',
    endpoints: [],
    rxBytes: 0,
    txBytes: 0,
    createdAt: '2026-01-01T00:00:00Z',
    approvalStatus: 'approved',
    advertisedRoutes: [],
    approvedRoutes: [],
    exitNodeCapable: false,
    exitNodeApproved: false,
    nat64EgressCapable: false,
    nat64EgressApproved: false,
    ...over,
  } as Peer;
}

describe('summarize', () => {
  it('counts members, not devices still waiting for approval', () => {
    const s = summarize([peer(), peer({ status: 'offline' }), peer({ approvalStatus: 'pending' })], [], 0);
    expect(s.devices).toEqual({ total: 2, online: 1, offline: 1, pending: 1 });
  });

  it('gives the share of direct paths among devices that reported one', () => {
    const s = summarize(
      [
        peer({ connectionPath: 'direct' }),
        peer({ connectionPath: 'direct' }),
        peer({ connectionPath: 'direct' }),
        peer({ connectionPath: 'relay' }),
        peer({ connectionPath: 'unknown' }),
        peer({ connectionPath: 'direct', status: 'offline' }),
      ],
      [],
      0,
    );
    expect(s.paths).toEqual({ direct: 3, relay: 1, unknown: 1, known: 4, directPct: 75, of: 'devices' });
  });

  it('says nothing about paths or latency when nobody reported', () => {
    const s = summarize([peer()], [], 0);
    expect(s.paths.directPct).toBeNull();
    expect(s.latencyMs).toBeNull();
  });

  it('takes the median latency of online devices', () => {
    const s = summarize(
      [
        peer({ connectionLatencyMs: 10 }),
        peer({ connectionLatencyMs: 30 }),
        peer({ connectionLatencyMs: 400 }),
        peer({ connectionLatencyMs: 5, status: 'offline' }),
      ],
      [],
      0,
    );
    expect(s.latencyMs).toBe(30);
  });

  // The same rule the controller pushes by: approved and still advertised.
  it('counts a route as in effect only while advertised and approved', () => {
    const s = summarize(
      [
        peer({ advertisedRoutes: ['10.0.0.0/24', '10.1.0.0/24'], approvedRoutes: ['10.0.0.0/24'] }),
        peer({ advertisedRoutes: [], approvedRoutes: ['10.9.0.0/24'] }),
      ],
      [],
      0,
    );
    expect(s.routes).toEqual({ inEffect: 1, awaiting: 1, routers: 1 });
  });

  it('lists what needs attention, most blocking first', () => {
    const s = summarize(
      [
        peer({ approvalStatus: 'pending' }),
        peer({ status: 'offline' }),
        peer({ advertisedRoutes: ['10.1.0.0/24'] }),
        peer({ exitNodeCapable: true }),
        peer({ upgradeAvailable: true }),
      ],
      [{ enabled: true, lastHealthStatus: 'unhealthy' }, { enabled: false, lastHealthStatus: 'unhealthy' }],
      2,
    );
    expect(s.attention.map((a) => a.kind)).toEqual([
      'pendingDevices',
      'relaysDown',
      'routesAwaiting',
      'exitNodesAwaiting',
      'recommendations',
      'offlineDevices',
      'outdatedClients',
    ]);
    expect(s.relays).toEqual({ total: 1, healthy: 0, down: 1 });
  });

  it('has nothing to say about a healthy network', () => {
    expect(summarize([peer({ connectionPath: 'direct' })], [{ enabled: true, lastHealthStatus: 'healthy' }], 0).attention).toEqual([]);
  });

  it('ranks the devices that moved the most data and leaves out the idle', () => {
    const s = summarize([peer({ hostname: 'a', rxBytes: 5 }), peer({ hostname: 'b', rxBytes: 5, txBytes: 20 }), peer({ hostname: 'c' })], [], 0);
    expect(s.busiest.map((b) => [b.hostname, b.bytes])).toEqual([['b', 25], ['a', 5]]);
  });
});

describe('meshLayout', () => {
  it('keeps the devices that do something for the network when it has to cut', () => {
    const many = Array.from({ length: 40 }, () => peer());
    const router = peer({ hostname: 'zz-router', advertisedRoutes: ['10.0.0.0/24'], approvedRoutes: ['10.0.0.0/24'] });
    const layout = meshLayout([...many, router], 10);
    expect(layout.nodes).toHaveLength(10);
    expect(layout.hidden).toBe(31);
    expect(layout.nodes.find((node) => node.label === 'zz-router')?.routes).toEqual(['10.0.0.0/24']);
  });

  it('is the same picture for the same devices in any order', () => {
    const peers = Array.from({ length: 6 }, () => peer());
    expect(meshLayout([...peers].reverse())).toEqual(meshLayout(peers));
  });

  it('shows how each device reaches the mesh', () => {
    const layout = meshLayout([
      peer({ hostname: 'a', connectionPath: 'direct' }),
      peer({ hostname: 'b', connectionPath: 'relay' }),
      peer({ hostname: 'c' }),
      peer({ hostname: 'd', status: 'offline', connectionPath: 'direct', screenSharing: true }),
    ]);
    expect(layout.nodes.map((node) => node.state)).toEqual(['direct', 'relay', 'online', 'offline']);
    expect(layout.nodes[3].screen).toBe(false);
  });
});

describe('with reported tunnels', () => {
  const link = (a: string, b: string, path: 'direct' | 'relay', latencyMs?: number) => ({ a, b, path, latencyMs, rxBytes: 0, txBytes: 0, reporters: 2 });

  it('counts pairs instead of devices, and takes latency from the tunnels', () => {
    const a = peer({ connectionPath: 'relay', connectionLatencyMs: 900 });
    const b = peer({ connectionPath: 'relay', connectionLatencyMs: 900 });
    const c = peer();
    const s = summarize([a, b, c], [], 0, [link(a.id, b.id, 'direct', 12), link(a.id, c.id, 'direct', 20), link(b.id, c.id, 'relay', 150)]);
    expect(s.paths).toEqual({ direct: 2, relay: 1, unknown: 0, known: 3, directPct: 67, of: 'links' });
    expect(s.latencyMs).toBe(20);
  });

  it('draws an edge per pair on the map, relayed ones last, and skips devices not drawn', () => {
    const a = peer({ hostname: 'a' });
    const b = peer({ hostname: 'b' });
    const c = peer({ hostname: 'c' });
    const d = peer({ hostname: 'd' });
    const links = [link(a.id, c.id, 'relay'), link(a.id, b.id, 'direct', 7), link(a.id, 'gone', 'direct')];
    const layout = meshLayout([a, b, c, d], 24, 720, 460, links);
    const edges = mapEdges(layout, links);
    expect(edges.map((e) => [e.from, e.to, e.path])).toEqual([
      ['a', 'b', 'direct'],
      ['a', 'c', 'relay'],
    ]);
    // A device is relayed only when every tunnel it has is; one with
    // no tunnel up is simply online.
    expect(layout.nodes.map((n) => [n.label, n.state])).toEqual([
      ['a', 'direct'],
      ['b', 'direct'],
      ['c', 'relay'],
      ['d', 'online'],
    ]);
  });
});
