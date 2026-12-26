// SPDX-License-Identifier: AGPL-3.0-or-later

import { notFound } from 'next/navigation';

// Any address no page answers ends here, so it is shown the console's
// own "not found" (not-found.tsx beside the layout) inside the layout.
// Without it Next rendered its built-in page, which has its own <html>
// and crashed inside ours.
export default function UnknownPage() {
  notFound();
}
