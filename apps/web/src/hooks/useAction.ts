// SPDX-License-Identifier: AGPL-3.0-or-later

'use client';

import { useCallback, useReducer, useRef } from 'react';
import { actionState, type ActionState } from '@/lib/action';

type Outcome = { ok: true } | { ok: false; error: string };

// useAction runs server actions one at a time and says which one is
// running; see lib/action for the states. A request that throws — the
// browser is offline, the app was redeployed — becomes a failure of
// that action instead of an error that replaces the page.
export function useAction<N extends string>(failedText: string) {
  const [state, dispatch] = useReducer(actionState<N>, { kind: 'idle' } as ActionState<N>);
  const runs = useRef(0);
  const busy = useRef(false);

  const run = useCallback(
    async (name: N, request: () => Promise<Outcome>, onDone?: () => void) => {
      if (busy.current) return;
      busy.current = true;
      const id = ++runs.current;
      dispatch({ type: 'start', name, run: id });
      try {
        const res = await request();
        if (res.ok) {
          dispatch({ type: 'done', run: id });
          onDone?.();
        } else {
          dispatch({ type: 'fail', run: id, error: res.error });
        }
      } catch {
        dispatch({ type: 'fail', run: id, error: failedText });
      } finally {
        busy.current = false;
      }
    },
    [failedText],
  );

  return {
    state,
    run,
    reset: useCallback(() => dispatch({ type: 'reset' }), []),
    running: state.kind === 'running' ? state.name : null,
    error: state.kind === 'failed' ? state.error : null,
  };
}
