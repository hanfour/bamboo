// SPDX-License-Identifier: AGPL-3.0-or-later

'use client';

import { createContext, useContext } from 'react';
import type { Link } from '@/lib/links';

// The tunnels that are up, and the names of the devices at their ends,
// for the device panel. A context because the panel sits several
// components below the page that fetched them.
export type PeerLinks = { links: Link[]; names: Record<string, string> };

const Ctx = createContext<PeerLinks>({ links: [], names: {} });

export const PeerLinksProvider = Ctx.Provider;
export const usePeerLinks = () => useContext(Ctx);
