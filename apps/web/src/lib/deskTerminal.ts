// SPDX-License-Identifier: AGPL-3.0-or-later

// The admin console's terminal on a device, as one value:
//
//   idle → open(opId) → idle            the shell exited or was closed
//                     → dropped(opId)   the stream broke; the shell may live on
//   dropped → idle                      closed (whatever the device answers)
//           → open                      a new shell replaces the old one
//
// It used to be "is there an opId", and a broken stream kept the id:
// Start stayed disabled, input went to a shell whose output no longer
// arrived, and when that shell had also ended Close failed, so nothing
// got the panel out of that state but reopening the drawer.

export type DeskTerminal =
  | { kind: 'idle' }
  | { kind: 'open'; opId: string }
  | { kind: 'dropped'; opId: string };

export type DeskTerminalEvent =
  | { type: 'started'; opId: string }
  | { type: 'exited'; opId: string }
  | { type: 'streamBroke'; opId: string }
  | { type: 'closed' };

export function deskTerminal(state: DeskTerminal, ev: DeskTerminalEvent): DeskTerminal {
  switch (ev.type) {
    case 'started':
      return { kind: 'open', opId: ev.opId };
    case 'exited':
      // News about a shell that is no longer the current one changes nothing.
      return state.kind !== 'idle' && state.opId === ev.opId ? { kind: 'idle' } : state;
    case 'streamBroke':
      return state.kind === 'open' && state.opId === ev.opId ? { kind: 'dropped', opId: ev.opId } : state;
    case 'closed':
      return { kind: 'idle' };
  }
}

// What each state allows.
export const canStart = (s: DeskTerminal) => s.kind !== 'open';
export const canType = (s: DeskTerminal) => s.kind === 'open';
export const canClose = (s: DeskTerminal) => s.kind !== 'idle';

// Terminal output arrives in chunks cut at arbitrary bytes. One decoder
// per stream keeps a character split across two chunks whole; a new
// decoder per chunk turned it into two replacement marks.
export function chunkDecoder(): (data: string) => string {
  const decoder = new TextDecoder();
  return (data) => {
    try {
      const body = JSON.parse(data) as { data?: string };
      if (!body.data) return '';
      const binary = atob(body.data);
      const bytes = new Uint8Array(binary.length);
      for (let i = 0; i < binary.length; i += 1) bytes[i] = binary.charCodeAt(i);
      return decoder.decode(bytes, { stream: true });
    } catch {
      return data;
    }
  };
}

// The page keeps this much output; a long-running command would
// otherwise grow the page without limit.
export const OUTPUT_LIMIT = 200_000;

export function appendOutput(prev: string, more: string): string {
  const next = prev + more;
  return next.length > OUTPUT_LIMIT ? next.slice(next.length - OUTPUT_LIMIT) : next;
}
