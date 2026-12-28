// SPDX-License-Identifier: Apache-2.0

// A small explicit state machine.
//
// The viewer used to keep each lifecycle in a handful of flags
// (connected, closing, refused, a retry timer, ...), and which
// combinations were meant was only in the reader's head. A machine
// names the states, lists the moves between them in one table, and
// calls one function on every move, so what is on the screen is
// always derived from one value.
//
// The current state is also written to <html data-NAME="STATE">, where
// a style sheet, a test or an agent driving the page can read it
// without knowing the script.

export function machine(name, table, initial, onChange) {
  let state = initial;
  let detail = {};
  const root = document.documentElement;
  root.dataset[name] = initial;
  return {
    get state() {
      return state;
    },
    get detail() {
      return detail;
    },
    is(...states) {
      return states.includes(state);
    },
    // to moves to next when the table allows it from here, and
    // reports whether it did. A move the table does not list is a
    // bug in the caller: it is refused and named on the console.
    to(next, d = {}) {
      if (!table[state] || !table[state].includes(next)) {
        console.warn(`${name}: no move from "${state}" to "${next}"`);
        return false;
      }
      const prev = state;
      state = next;
      detail = d;
      root.dataset[name] = next;
      if (onChange) onChange(next, prev, d);
      return true;
    },
  };
}
