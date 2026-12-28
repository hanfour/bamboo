// SPDX-License-Identifier: Apache-2.0

// Browser key events to X11 keysyms.

const NAMED = {
  Backspace: 0xff08,
  Tab: 0xff09,
  Enter: 0xff0d,
  Escape: 0xff1b,
  Delete: 0xffff,
  Home: 0xff50,
  ArrowLeft: 0xff51,
  ArrowUp: 0xff52,
  ArrowRight: 0xff53,
  ArrowDown: 0xff54,
  PageUp: 0xff55,
  PageDown: 0xff56,
  End: 0xff57,
  Insert: 0xff63,
  ContextMenu: 0xff67,
  Pause: 0xff13,
  ScrollLock: 0xff14,
  PrintScreen: 0xff61,
  NumLock: 0xff7f,
  CapsLock: 0xffe5,
  AltGraph: 0xfe03,
  Clear: 0xff0b,
  Help: 0xff6a,
};

// [left, right]
const MODIFIERS = {
  Shift: [0xffe1, 0xffe2],
  Control: [0xffe3, 0xffe4],
  Alt: [0xffe9, 0xffea],
  Meta: [0xffeb, 0xffec],
  OS: [0xffeb, 0xffec],
};

const NUMPAD = {
  '+': 0xffab,
  '-': 0xffad,
  '*': 0xffaa,
  '/': 0xffaf,
  '.': 0xffae,
  ',': 0xffac,
  Enter: 0xff8d,
};

export const KEYSYM = {
  Control: 0xffe3,
  Alt: 0xffe9,
  Super: 0xffeb,
  Shift: 0xffe1,
  Delete: 0xffff,
  Escape: 0xff1b,
  Tab: 0xff09,
  BackSpace: 0xff08,
  Return: 0xff0d,
};

// charKeysym returns the keysym of one Unicode code point.
export function charKeysym(cp) {
  if ((cp >= 0x20 && cp <= 0x7e) || (cp >= 0xa0 && cp <= 0xff)) return cp;
  if (cp === 0x0a || cp === 0x0d) return 0xff0d;
  if (cp === 0x09) return 0xff09;
  return (0x01000000 | cp) >>> 0;
}

// keysymOf maps a keydown or keyup event. It returns 0 for keys that
// produce nothing on their own, such as a dead key.
export function keysymOf(e) {
  const key = e.key;
  if (!key || key === 'Dead' || key === 'Unidentified' || key === 'Process') return 0;
  const right = e.location === 2;
  if (MODIFIERS[key]) return MODIFIERS[key][right ? 1 : 0];
  if (e.location === 3) {
    if (NUMPAD[key]) return NUMPAD[key];
    if (key.length === 1 && key >= '0' && key <= '9') return 0xffb0 + (key.charCodeAt(0) - 48);
  }
  if (NAMED[key]) return NAMED[key];
  const fn = /^F(\d{1,2})$/.exec(key);
  if (fn) return 0xffbd + Number(fn[1]);
  const cp = key.codePointAt(0);
  // A name longer than one character that is not in the tables is a
  // key this viewer does not forward.
  if (key.length > (cp > 0xffff ? 2 : 1)) return 0;
  return charKeysym(cp);
}

// Keyboard forwards a DOM element's key events to an RFB connection
// and remembers which keysym each physical key sent, so the release
// matches the press even when the modifiers changed in between.
export class Keyboard {
  constructor(target, send) {
    this.send = send;
    this.down = new Map();
    // swapCommand sends the Mac Command key as Control, for Linux
    // and Windows devices.
    this.swapCommand = false;
    this.onDown = (e) => this.handle(e, true);
    this.onUp = (e) => this.handle(e, false);
    this.onBlur = () => this.releaseAll();
    target.addEventListener('keydown', this.onDown);
    target.addEventListener('keyup', this.onUp);
    target.addEventListener('blur', this.onBlur);
    window.addEventListener('blur', this.onBlur);
    this.target = target;
  }

  handle(e, down) {
    if (e.isComposing) return;
    e.preventDefault();
    e.stopPropagation();
    const id = e.code || e.key;
    if (down) {
      let sym = keysymOf(e);
      if (!sym) return;
      if (this.swapCommand && (sym === 0xffeb || sym === 0xffec)) sym = sym === 0xffeb ? 0xffe3 : 0xffe4;
      this.down.set(id, sym);
      this.send(sym, true);
      // macOS swallows the keyup of any key pressed while Command
      // is held. Release such keys right away.
      if (e.metaKey && !MODIFIERS[e.key]) {
        this.send(sym, false);
        this.down.delete(id);
      }
      return;
    }
    const sym = this.down.get(id);
    if (sym) {
      this.down.delete(id);
      this.send(sym, false);
    }
  }

  releaseAll() {
    for (const sym of this.down.values()) this.send(sym, false);
    this.down.clear();
  }

  // tap sends a chord such as Ctrl+Alt+Delete: all down in order, all
  // up in reverse.
  tap(...syms) {
    for (const s of syms) this.send(s, true);
    for (const s of syms.reverse()) this.send(s, false);
  }

  // type sends text as key presses.
  type(text) {
    for (const ch of text) {
      const sym = charKeysym(ch.codePointAt(0));
      this.send(sym, true);
      this.send(sym, false);
    }
  }

  destroy() {
    this.releaseAll();
    this.target.removeEventListener('keydown', this.onDown);
    this.target.removeEventListener('keyup', this.onUp);
    this.target.removeEventListener('blur', this.onBlur);
    window.removeEventListener('blur', this.onBlur);
  }
}
