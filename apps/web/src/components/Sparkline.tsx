// SPDX-License-Identifier: AGPL-3.0-or-later

import { sparkPath, thin, type Series } from '@/lib/links';

// Sparkline is the shape of one figure over a period: no axis, no
// numbers, a line and a dot where it is now. The tile above it carries
// the value; `label` says in words what the line shows, with its range,
// for anyone who cannot see it. Draws nothing for fewer than two
// points — one sample is not a trend.
export function Sparkline({ series, label, width = 120, height = 28 }: { series: Series; label: (range: { min: number; max: number }) => string; width?: number; height?: number }) {
  const spark = sparkPath(thin(series), width, height);
  if (!spark) return null;
  return (
    <svg viewBox={`0 0 ${width} ${height}`} role="img" aria-label={label({ min: spark.min, max: spark.max })} preserveAspectRatio="none" className="mt-3 block h-7 w-full overflow-visible">
      {spark.paths.map((d) => (
        <path key={d} d={d} fill="none" className="stroke-bamboo-300" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" vectorEffect="non-scaling-stroke" />
      ))}
      {spark.last && <circle cx={spark.last.x} cy={spark.last.y} r="2.5" className="fill-bamboo-50" />}
    </svg>
  );
}
