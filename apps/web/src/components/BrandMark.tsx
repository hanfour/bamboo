// SPDX-License-Identifier: AGPL-3.0-or-later

// The mark: two bamboo stalks, jointed. Same strokes as the Screens
// viewer's icon, so the console and the viewer read as one product.
export function BrandMark({ className = 'h-5 w-5' }: { className?: string }) {
  return (
    <svg viewBox="0 0 20 20" className={`${className} text-accent`} fill="none" stroke="currentColor" strokeWidth="3" strokeLinecap="round" aria-hidden>
      <path d="M7 17v-6M7 7V3" />
      <path d="M13 17V9M13 5V3" opacity=".6" />
    </svg>
  );
}
