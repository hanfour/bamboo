// SPDX-License-Identifier: AGPL-3.0-or-later

import type { Peer } from './types';

// What the overview says about the network, worked out from the device
// list the console already has. One function, so the numbers on the
// page, the map and the "needs attention" list cannot disagree.

export type RelayLike = { enabled: boolean; lastHealthStatus?: 'unknown' | 'healthy' | 'unhealthy' };

// Attention is one thing an admin should look at, in the order they
// should look: what blocks people first, housekeeping last.
export type Attention =
  | { kind: 'pendingDevices'; count: number }
  | { kind: 'relaysDown'; count: number }
  | { kind: 'routesAwaiting'; count: number; peerId: string }
  | { kind: 'exitNodesAwaiting'; count: number; peerId: string }
  | { kind: 'recommendations'; count: number }
  | { kind: 'offlineDevices'; count: number }
  | { kind: 'outdatedClients'; count: number };

export type NetworkSummary = {
  devices: { total: number; online: number; offline: number; pending: number };
  // How online devices reach the mesh. `known` is direct + relay; a
  // device that has not reported yet is in neither.
  paths: { direct: number; relay: number; unknown: number; known: number; directPct: number | null };
  // Median over online devices that reported one; null when none did.
  latencyMs: number | null;
  traffic: { rx: number; tx: number };
  // The devices that moved the most data, largest first; none that moved nothing.
  busiest: { id: string; hostname: string; bytes: number }[];
  // A route is in effect when it is advertised and approved.
  routes: { inEffect: number; awaiting: number; routers: number };
  exitNodes: { approved: number; awaiting: number; inUseBy: number };
  screens: number;
  relays: { total: number; healthy: number; down: number };
  attention: Attention[];
};

export function effectiveRoutes(p: Pick<Peer, 'advertisedRoutes' | 'approvedRoutes'>): string[] {
  const advertised = new Set(p.advertisedRoutes ?? []);
  return (p.approvedRoutes ?? []).filter((r) => advertised.has(r));
}

export function awaitingRoutes(p: Pick<Peer, 'advertisedRoutes' | 'approvedRoutes'>): string[] {
  const approved = new Set(p.approvedRoutes ?? []);
  return (p.advertisedRoutes ?? []).filter((r) => !approved.has(r));
}

function median(values: number[]): number | null {
  if (values.length === 0) return null;
  const sorted = [...values].sort((a, b) => a - b);
  const mid = sorted.length >> 1;
  return sorted.length % 2 ? sorted[mid] : Math.round((sorted[mid - 1] + sorted[mid]) / 2);
}

export function summarize(peers: readonly Peer[], relays: readonly RelayLike[], recommendations: number): NetworkSummary {
  const members = peers.filter((p) => p.approvalStatus === 'approved');
  const online = members.filter((p) => p.status === 'online');
  const pending = peers.filter((p) => p.approvalStatus === 'pending').length;

  const direct = online.filter((p) => p.connectionPath === 'direct').length;
  const relay = online.filter((p) => p.connectionPath === 'relay').length;
  const known = direct + relay;

  const withRoutesAwaiting = members.filter((p) => awaitingRoutes(p).length > 0);
  const exitAwaiting = members.filter((p) => p.exitNodeCapable && !p.exitNodeApproved);
  const enabledRelays = relays.filter((r) => r.enabled);
  const relaysDown = enabledRelays.filter((r) => r.lastHealthStatus === 'unhealthy').length;
  const offline = members.length - online.length;
  const outdated = members.filter((p) => p.upgradeAvailable).length;

  const attention: Attention[] = [];
  if (pending > 0) attention.push({ kind: 'pendingDevices', count: pending });
  if (relaysDown > 0) attention.push({ kind: 'relaysDown', count: relaysDown });
  if (withRoutesAwaiting.length > 0) {
    attention.push({
      kind: 'routesAwaiting',
      count: withRoutesAwaiting.reduce((n, p) => n + awaitingRoutes(p).length, 0),
      peerId: withRoutesAwaiting[0].id,
    });
  }
  if (exitAwaiting.length > 0) {
    attention.push({ kind: 'exitNodesAwaiting', count: exitAwaiting.length, peerId: exitAwaiting[0].id });
  }
  if (recommendations > 0) attention.push({ kind: 'recommendations', count: recommendations });
  if (offline > 0) attention.push({ kind: 'offlineDevices', count: offline });
  if (outdated > 0) attention.push({ kind: 'outdatedClients', count: outdated });

  return {
    devices: { total: members.length, online: online.length, offline, pending },
    paths: {
      direct,
      relay,
      unknown: online.length - known,
      known,
      directPct: known > 0 ? Math.round((direct / known) * 100) : null,
    },
    latencyMs: median(online.map((p) => p.connectionLatencyMs).filter((v): v is number => typeof v === 'number')),
    traffic: {
      rx: members.reduce((n, p) => n + (p.rxBytes || 0), 0),
      tx: members.reduce((n, p) => n + (p.txBytes || 0), 0),
    },
    busiest: members
      .map((p) => ({ id: p.id, hostname: p.hostname, bytes: (p.rxBytes || 0) + (p.txBytes || 0) }))
      .filter((b) => b.bytes > 0)
      .sort((a, b) => b.bytes - a.bytes || a.hostname.localeCompare(b.hostname))
      .slice(0, 5),
    routes: {
      inEffect: members.reduce((n, p) => n + effectiveRoutes(p).length, 0),
      awaiting: withRoutesAwaiting.reduce((n, p) => n + awaitingRoutes(p).length, 0),
      routers: members.filter((p) => effectiveRoutes(p).length > 0).length,
    },
    exitNodes: {
      approved: members.filter((p) => p.exitNodeApproved).length,
      awaiting: exitAwaiting.length,
      inUseBy: members.filter((p) => p.usingExitNodePeerId).length,
    },
    screens: online.filter((p) => p.screenSharing).length,
    relays: {
      total: enabledRelays.length,
      healthy: enabledRelays.filter((r) => r.lastHealthStatus === 'healthy').length,
      down: relaysDown,
    },
    attention,
  };
}

// ---------------------------------------------------------------- map

export type MapNode = {
  id: string;
  label: string;
  x: number;
  y: number;
  state: 'direct' | 'relay' | 'online' | 'offline';
  exitNode: boolean;
  screen: boolean;
  routes: string[];
};

export type MeshMapLayout = { nodes: MapNode[]; hidden: number; width: number; height: number; cx: number; cy: number };

// meshLayout places devices on a circle round the mesh. Devices that
// do something for the network (route a subnet, act as an exit node,
// share a screen) come first, then online before offline, then by
// name — so the picture is stable from one load to the next and what
// is cut off at `max` is the least interesting part.
// The ring is an ellipse, wider than tall, and starts half a step off
// the top: names are written outward from each device, and at the very
// top and bottom of a circle they would run into each other.
export function meshLayout(peers: readonly Peer[], max = 24, width = 720, height = 460): MeshMapLayout {
  const members = peers.filter((p) => p.approvalStatus === 'approved');
  const weight = (p: Peer) =>
    (effectiveRoutes(p).length > 0 ? 8 : 0) +
    (p.exitNodeApproved ? 4 : 0) +
    (p.screenSharing ? 2 : 0) +
    (p.status === 'online' ? 1 : 0);
  const ordered = [...members].sort((a, b) => weight(b) - weight(a) || a.hostname.localeCompare(b.hostname));
  const shown = ordered.slice(0, max).sort((a, b) => a.hostname.localeCompare(b.hostname));
  const cx = width / 2;
  const cy = height / 2;
  const rx = 236;
  const ry = height / 2 - 44;
  const nodes = shown.map((p, i): MapNode => {
    const angle = ((i + 0.5) / Math.max(shown.length, 1)) * 2 * Math.PI - Math.PI / 2;
    const online = p.status === 'online';
    return {
      id: p.id,
      label: p.hostname,
      x: Math.round((cx + rx * Math.cos(angle)) * 10) / 10,
      y: Math.round((cy + ry * Math.sin(angle)) * 10) / 10,
      state: !online ? 'offline' : p.connectionPath === 'direct' ? 'direct' : p.connectionPath === 'relay' ? 'relay' : 'online',
      exitNode: p.exitNodeApproved,
      screen: online && Boolean(p.screenSharing),
      routes: effectiveRoutes(p),
    };
  });
  return { nodes, hidden: members.length - shown.length, width, height, cx, cy };
}
