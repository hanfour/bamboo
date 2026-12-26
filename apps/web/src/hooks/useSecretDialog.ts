// SPDX-License-Identifier: AGPL-3.0-or-later

'use client';

import { useCallback, useReducer, useRef } from 'react';
import { secretDialog, type SecretDialog } from '@/lib/secretDialog';

type Outcome<R> = { ok: true; result: R } | { ok: false; error: string };

// useSecretDialog drives a create-then-reveal dialog; see
// lib/secretDialog for the states. submit takes the request itself; a
// request that throws (the browser is offline, the app was redeployed)
// lands in the form's error like any other failure instead of taking
// the page down.
export function useSecretDialog<R>(failedText: string) {
  const [state, dispatch] = useReducer(secretDialog<R>, { kind: 'closed' } as SecretDialog<R>);
  const runs = useRef(0);

  const submit = useCallback(
    async (request: () => Promise<Outcome<R>>) => {
      const run = ++runs.current;
      dispatch({ type: 'submit', run });
      try {
        const res = await request();
        if (res.ok) dispatch({ type: 'succeeded', run, result: res.result });
        else dispatch({ type: 'failed', run, error: res.error });
      } catch {
        dispatch({ type: 'failed', run, error: failedText });
      }
    },
    [failedText],
  );

  return {
    state,
    open: useCallback(() => dispatch({ type: 'open' }), []),
    // dismiss is for the backdrop and Esc; close for the dialog's own
    // Cancel and Done buttons.
    dismiss: useCallback(() => dispatch({ type: 'dismiss' }), []),
    close: useCallback(() => dispatch({ type: 'close' }), []),
    submit,
  };
}
