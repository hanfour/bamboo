// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, expect, it } from 'vitest';
import { directPctSeries, linkStats, linksOf, sparkPath, thin, trafficRateSeries, type Link, type NetworkSample } from './links';

const link = (a: string, b: string, path: Link['path'], latencyMs?: number, rx = 0, tx = 0): Link => ({ a, b, path, latencyMs, rxBytes: rx, txBytes: tx, reporters: 1 });
const sample = (at: string, over: Partial<NetworkSample> = {}): NetworkSample => ({ at, totalPeers: 0, onlinePeers: 0, directLinks: 0, relayLinks: 0, rxBytes: 0, txBytes: 0, ...over });

describe('linkStats', () => {
  it('counts pairs and takes the median of measured round trips', () => {
    const s = linkStats([link('a', 'b', 'direct', 10), link('a', 'c', 'relay', 200), link('b', 'c', 'direct', 30), link('c', 'd', 'direct')]);
    expect(s).toEqual({ total: 4, direct: 3, relay: 1, directPct: 75, latencyMs: 30 });
  });
  it('has no share and no latency without links', () => {
    expect(linkStats([])).toEqual({ total: 0, direct: 0, relay: 0, directPct: null, latencyMs: null });
  });
});

describe('linksOf', () => {
  it('shows each tunnel from the asked device, swapping counters at the far end', () => {
    const links = [link('a', 'b', 'direct', 5, 100, 7), link('b', 'c', 'relay')];
    expect(linksOf(links, 'a')).toEqual([{ peerId: 'b', path: 'direct', latencyMs: 5, rxBytes: 100, txBytes: 7 }]);
    expect(linksOf(links, 'b')).toEqual([
      { peerId: 'a', path: 'direct', latencyMs: 5, rxBytes: 7, txBytes: 100 },
      { peerId: 'c', path: 'relay', latencyMs: undefined, rxBytes: 0, txBytes: 0 },
    ]);
    expect(linksOf(links, 'z')).toEqual([]);
  });
});

describe('series', () => {
  it('direct share is null when no link was up', () => {
    expect(directPctSeries([sample('t', { directLinks: 3, relayLinks: 1 }), sample('t')])).toEqual([75, null]);
  });
  it('traffic rate is the growth per second, and a falling total is a gap', () => {
    const s = [
      sample('2026-01-01T00:00:00Z', { rxBytes: 1000 }),
      sample('2026-01-01T00:05:00Z', { rxBytes: 1000, txBytes: 3000 }),
      sample('2026-01-01T00:10:00Z', { rxBytes: 10 }),
      sample('2026-01-01T00:15:00Z', { rxBytes: 610 }),
    ];
    expect(trafficRateSeries(s)).toEqual([10, null, 2]);
  });
  it('thin averages buckets and keeps short series as they are', () => {
    expect(thin([1, 2, 3], 48)).toEqual([1, 2, 3]);
    expect(thin([1, 3, null, null, 5, 7], 3)).toEqual([2, null, 6]);
  });
});

describe('sparkPath', () => {
  it('is null for fewer than two values', () => {
    expect(sparkPath([], 100, 20)).toBeNull();
    expect(sparkPath([4, null], 100, 20)).toBeNull();
  });
  it('puts the highest value at the top and the lowest at the bottom', () => {
    const s = sparkPath([0, 10, 5], 100, 20, 2)!;
    expect(s.paths).toEqual(['M0 18L50 2L100 10']);
    expect(s.last).toEqual({ x: 100, y: 10 });
    expect([s.min, s.max]).toEqual([0, 10]);
  });
  it('breaks the line at a gap and runs a flat series along the middle', () => {
    expect(sparkPath([1, 1, null, 1, 1], 80, 20)!.paths).toEqual(['M0 10L20 10', 'M60 10L80 10']);
  });
});
