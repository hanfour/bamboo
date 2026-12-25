// SPDX-License-Identifier: AGPL-3.0-or-later

// What the controller knows about tunnels between devices
// (GET /api/v1/links) and about the network over time
// (GET /api/v1/overview/history), and the arithmetic the overview does
// with them. Pure functions: the page and its tests share them.

export type Link = {
  a: string;
  b: string;
  path: 'direct' | 'relay';
  latencyMs?: number;
  rxBytes: number;
  txBytes: number;
  lastHandshakeAt?: string;
  reporters: number;
};

export type NetworkSample = {
  at: string;
  totalPeers: number;
  onlinePeers: number;
  directLinks: number;
  relayLinks: number;
  latencyMs?: number;
  rxBytes: number;
  txBytes: number;
};

export type LinkStats = {
  total: number;
  direct: number;
  relay: number;
  directPct: number | null;
  latencyMs: number | null;
};

function median(values: number[]): number | null {
  if (values.length === 0) return null;
  const sorted = [...values].sort((x, y) => x - y);
  const mid = sorted.length >> 1;
  return sorted.length % 2 ? sorted[mid] : Math.round((sorted[mid - 1] + sorted[mid]) / 2);
}

export function linkStats(links: readonly Link[]): LinkStats {
  const direct = links.filter((l) => l.path === 'direct').length;
  return {
    total: links.length,
    direct,
    relay: links.length - direct,
    directPct: links.length > 0 ? Math.round((direct / links.length) * 100) : null,
    latencyMs: median(links.map((l) => l.latencyMs).filter((v): v is number => typeof v === 'number')),
  };
}

// linksOf returns one device's tunnels, each seen from that device:
// who is at the other end, how, and how much it received and sent.
export type DeviceLink = {
  peerId: string;
  path: 'direct' | 'relay';
  latencyMs?: number;
  rxBytes: number;
  txBytes: number;
};

export function linksOf(links: readonly Link[], id: string): DeviceLink[] {
  const out: DeviceLink[] = [];
  for (const l of links) {
    if (l.a === id)
      out.push({
        peerId: l.b,
        path: l.path,
        latencyMs: l.latencyMs,
        rxBytes: l.rxBytes,
        txBytes: l.txBytes,
      });
    // The stored counters are A's: B received what A sent.
    else if (l.b === id)
      out.push({
        peerId: l.a,
        path: l.path,
        latencyMs: l.latencyMs,
        rxBytes: l.txBytes,
        txBytes: l.rxBytes,
      });
  }
  return out;
}

// A series is what one figure did over the samples; null where the
// controller had nothing to say.
export type Series = (number | null)[];

export function onlineSeries(samples: readonly NetworkSample[]): Series {
  return samples.map((s) => s.onlinePeers);
}

export function directPctSeries(samples: readonly NetworkSample[]): Series {
  return samples.map((s) => {
    const n = s.directLinks + s.relayLinks;
    return n > 0 ? Math.round((s.directLinks / n) * 100) : null;
  });
}

export function latencySeries(samples: readonly NetworkSample[]): Series {
  return samples.map((s) => (typeof s.latencyMs === 'number' ? s.latencyMs : null));
}

// trafficRateSeries turns running totals into bytes per second between
// samples. Totals fall when a device restarts its interface or leaves;
// a fall is a gap, not negative traffic.
export function trafficRateSeries(samples: readonly NetworkSample[]): Series {
  const out: Series = [];
  for (let i = 1; i < samples.length; i++) {
    const seconds = (Date.parse(samples[i].at) - Date.parse(samples[i - 1].at)) / 1000;
    const delta = samples[i].rxBytes + samples[i].txBytes - (samples[i - 1].rxBytes + samples[i - 1].txBytes);
    out.push(seconds > 0 && delta >= 0 ? delta / seconds : null);
  }
  return out;
}

// thin keeps a series drawable: at most `max` points, each the mean of
// its bucket, so a day of five-minute samples is not 288 path segments.
export function thin(series: Series, max = 48): Series {
  if (series.length <= max) return [...series];
  const out: Series = [];
  const size = series.length / max;
  for (let i = 0; i < max; i++) {
    const bucket = series.slice(Math.floor(i * size), Math.floor((i + 1) * size)).filter((v): v is number => v !== null);
    out.push(bucket.length ? bucket.reduce((x, y) => x + y, 0) / bucket.length : null);
  }
  return out;
}

export type Spark = {
  paths: string[];
  last: { x: number; y: number } | null;
  min: number;
  max: number;
};

// sparkPath lays a series out in a width×height box, leaving `pad` at
// top and bottom. A gap in the series is a gap in the line. A flat
// series runs along the middle. Returns null when there are fewer than
// two values: one point is not a trend.
export function sparkPath(series: Series, width: number, height: number, pad = 3): Spark | null {
  const values = series.filter((v): v is number => v !== null);
  if (values.length < 2) return null;
  const min = Math.min(...values);
  const max = Math.max(...values);
  const span = max - min;
  const step = series.length > 1 ? width / (series.length - 1) : 0;
  const y = (v: number) => (span === 0 ? height / 2 : pad + (1 - (v - min) / span) * (height - 2 * pad));
  const r = (n: number) => Math.round(n * 10) / 10;
  const paths: string[] = [];
  let current = '';
  let last: Spark['last'] = null;
  series.forEach((v, i) => {
    if (v === null) {
      if (current) paths.push(current);
      current = '';
      return;
    }
    const px = r(i * step);
    const py = r(y(v));
    current += `${current ? 'L' : 'M'}${px} ${py}`;
    last = { x: px, y: py };
  });
  if (current) paths.push(current);
  return { paths, last, min, max };
}
