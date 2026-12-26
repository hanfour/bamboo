// SPDX-License-Identifier: AGPL-3.0-or-later

// One server action at a time, by name:
//
//   idle → running(name) → idle            it worked
//                        → failed(name)    it did not; the error stays
//                                          until the next attempt
//
// The components used a boolean from useTransition plus an error
// string. The boolean cannot say which button is working, so "Reject"
// lit up "Approve", and it behaves differently under test than in
// production (see the audit note in docs/design/…-state-machines.md).

export type ActionState<N extends string = string> =
  | { kind: 'idle' }
  | { kind: 'running'; name: N; run: number }
  | { kind: 'failed'; name: N; error: string };

export type ActionEvent<N extends string = string> =
  | { type: 'start'; name: N; run: number }
  | { type: 'done'; run: number }
  | { type: 'fail'; run: number; error: string }
  | { type: 'reset' };

export function actionState<N extends string>(state: ActionState<N>, ev: ActionEvent<N>): ActionState<N> {
  switch (ev.type) {
    case 'start':
      // A second click while one is on its way starts nothing.
      return state.kind === 'running' ? state : { kind: 'running', name: ev.name, run: ev.run };
    case 'done':
      return state.kind === 'running' && state.run === ev.run ? { kind: 'idle' } : state;
    case 'fail':
      return state.kind === 'running' && state.run === ev.run
        ? { kind: 'failed', name: state.name, error: ev.error }
        : state;
    case 'reset':
      return state.kind === 'running' ? state : { kind: 'idle' };
  }
}
