// SPDX-License-Identifier: AGPL-3.0-or-later

// The life of a dialog that creates something and then shows a secret
// that exists only once (a pre-auth key, an invitation token):
//
//   closed → form → submitting → revealed → closed
//                 ↖ (failed) ↙
//
// It used to be `open`, `pending`, `error` and `result` side by side,
// which allowed "closed while submitting" (the answer then showed up in
// the next dialog opened) and let a click beside the dialog throw away
// a secret nobody had copied. Here a dialog can be dismissed — by the
// backdrop or Esc — only while it is a form; a secret is put away with
// its own button.

export type SecretDialog<R> =
  | { kind: 'closed' }
  | { kind: 'form'; error: string | null }
  // run tells this attempt from an earlier one whose answer is late.
  | { kind: 'submitting'; run: number }
  | { kind: 'revealed'; result: R };

export type SecretDialogEvent<R> =
  | { type: 'open' }
  | { type: 'submit'; run: number }
  | { type: 'succeeded'; run: number; result: R }
  | { type: 'failed'; run: number; error: string }
  // dismiss: the backdrop or Esc. close: the dialog's own button.
  | { type: 'dismiss' }
  | { type: 'close' };

export function secretDialog<R>(state: SecretDialog<R>, ev: SecretDialogEvent<R>): SecretDialog<R> {
  switch (ev.type) {
    case 'open':
      return state.kind === 'closed' ? { kind: 'form', error: null } : state;
    case 'submit':
      return state.kind === 'form' ? { kind: 'submitting', run: ev.run } : state;
    case 'succeeded':
      return state.kind === 'submitting' && state.run === ev.run ? { kind: 'revealed', result: ev.result } : state;
    case 'failed':
      return state.kind === 'submitting' && state.run === ev.run ? { kind: 'form', error: ev.error } : state;
    case 'dismiss':
      return state.kind === 'form' ? { kind: 'closed' } : state;
    case 'close':
      return state.kind === 'form' || state.kind === 'revealed' ? { kind: 'closed' } : state;
  }
}
