// SPDX-License-Identifier: Apache-2.0

// The viewer shell: the device library, the session view, and the
// glue between the browser's input events and an RFB connection.

import { RFB } from './rfb.js';
import { Keyboard, KEYSYM, charKeysym } from './keys.js';
import { STRINGS } from './strings.js';
import { AudioPlayer } from './audio.js';
import { machine } from './machine.js';

const $ = (id) => document.getElementById(id);
const lang = (navigator.language || 'en').toLowerCase().startsWith('zh') ? 'zh' : 'en';
const t = (key, ...args) => {
  let s = STRINGS[lang][key] ?? STRINGS.en[key] ?? key;
  args.forEach((a, i) => (s = s.replace(`{${i}}`, a)));
  return s;
};

const isMac = /Mac|iPhone|iPad/.test(navigator.platform || navigator.userAgent);
const coarse = matchMedia('(pointer: coarse)').matches;

const prefs = {
  get(key, fallback) {
    try {
      const v = localStorage.getItem(`bamboo.screens.${key}`);
      return v === null ? fallback : JSON.parse(v);
    } catch {
      return fallback;
    }
  },
  set(key, value) {
    try {
      localStorage.setItem(`bamboo.screens.${key}`, JSON.stringify(value));
    } catch {
      // Private browsing: the setting lasts for this page only.
    }
  },
};

let info = { library: false, sharing: false, name: '' };

// ---------------------------------------------------------------- library

// The device list: "loading" until the first answer, then "ready" or
// "failed". A later refresh that fails keeps the list it had and
// only says so, which is why there is no way back to "loading".
const libraryState = machine(
  'library',
  { loading: ['ready', 'failed'], ready: ['ready', 'failed'], failed: ['ready', 'failed'] },
  'loading',
);

const library = {
  peers: [],
  thumbs: new Map(),
  timer: 0,

  show() {
    $('session').hidden = true;
    $('library').hidden = false;
    document.title = 'bamboo screens';
    this.render();
    this.load();
    clearInterval(this.timer);
    this.timer = setInterval(() => document.hidden || this.load(), 10000);
  },

  hide() {
    clearInterval(this.timer);
    $('library').hidden = true;
  },

  async load() {
    try {
      const res = await fetch('api/peers', { cache: 'no-store' });
      if (!res.ok) throw new Error(String(res.status));
      this.peers = await res.json();
      libraryState.to('ready');
    } catch {
      libraryState.to('failed');
    }
    this.render();
  },

  // thumb shows the last picture of a device at once and fetches a
  // newer one in the background. A device that asks for a login has
  // none: it gets a lock instead.
  thumb(ip, card) {
    const known = this.thumbs.get(ip);
    // The list is drawn again while a picture is on its way, so the
    // card to fill is looked up when the picture arrives.
    const show = (card, state) => {
      const box = card.querySelector('.thumb');
      if (state.url) box.style.backgroundImage = `url(${state.url})`;
      box.classList.toggle('live', !!state.url);
      card.classList.toggle('locked', !!state.locked);
    };
    if (known) show(card, known);
    if (known && Date.now() - known.at < 20000) return;
    this.thumbs.set(ip, { ...known, at: Date.now() });
    fetch(`api/thumb?peer=${encodeURIComponent(ip)}`, { cache: 'no-store' })
      .then(async (res) => ({ blob: res.status === 200 ? await res.blob() : null, locked: res.status === 204 }))
      .then(({ blob, locked }) => {
        const old = this.thumbs.get(ip);
        if (old && old.url) URL.revokeObjectURL(old.url);
        const state = { at: Date.now(), url: blob ? URL.createObjectURL(blob) : '', locked };
        this.thumbs.set(ip, state);
        const live = document.querySelector(`.device[data-ip="${CSS.escape(ip)}"]`);
        if (live) show(live, state);
      })
      .catch(() => {});
  },

  // card builds the entry of one device: a picture card for a device
  // that shares a screen, a plain row for one that does not.
  card(p) {
    const b = document.createElement('button');
    b.type = 'button';
    b.className = 'device';
    b.dataset.screen = p.screen;
    b.dataset.ip = p.ip;
    const os = OS_NAMES[p.os] || (p.screen === 'mac' ? OS_NAMES.darwin : '');
    if (p.screen) {
      b.innerHTML =
        '<div class="thumb">' +
        '<svg class="i-screen" viewBox="0 0 24 24" aria-hidden="true"><rect x="3" y="4" width="18" height="12" rx="2"/><path d="M8 20h8M12 16v4"/></svg>' +
        '<svg class="i-lock" viewBox="0 0 24 24" aria-hidden="true"><rect x="5" y="11" width="14" height="9" rx="2"/><path d="M8 11V8a4 4 0 0 1 8 0v3"/></svg>' +
        '<span class="lock-note"></span><span class="go"></span></div>' +
        '<div class="text"><div class="name"></div><div class="meta"><span class="os"></span><span class="ip"></span></div></div>';
      b.querySelector('.lock-note').textContent = t('locked');
      b.querySelector('.go').textContent = t('open');
      this.thumb(p.ip, b);
    } else {
      b.innerHTML = '<span class="name"></span><span class="os"></span><span class="ip"></span>';
    }
    b.querySelector('.name').textContent = p.name || p.ip;
    b.querySelector('.os').textContent = os;
    b.querySelector('.ip').textContent = p.ip;
    b.title = p.screen ? t('openTitle', p.name || p.ip) : t('kindOff');
    b.addEventListener('click', () => {
      location.hash = `#peer=${encodeURIComponent(p.ip)}`;
    });
    return b;
  },

  // skeleton fills the page with the shape of what is coming, so the
  // first paint is the page and nothing jumps when the list arrives.
  skeleton() {
    const cards = [];
    for (let i = 0; i < 4; i++) {
      const d = document.createElement('div');
      d.className = 'device skeleton';
      d.innerHTML = '<div class="thumb"></div><div class="text"><div class="name">&nbsp;</div><div class="meta">&nbsp;</div></div>';
      cards.push(d);
    }
    $('lib-grid').replaceChildren(...cards);
    $('lib-grid').setAttribute('aria-busy', 'true');
    $('lib-sub').textContent = t('libLoading');
  },

  render() {
    if (libraryState.is('loading')) return this.skeleton();
    $('lib-grid').removeAttribute('aria-busy');
    const failed = libraryState.is('failed');
    const q = $('lib-search').value.trim().toLowerCase();
    const list = this.peers
      .filter((p) => !q || (p.name || '').toLowerCase().includes(q) || p.ip.includes(q))
      .sort((a, b) => (a.name || a.ip).localeCompare(b.name || b.ip));
    const on = list.filter((p) => p.screen);
    const off = list.filter((p) => !p.screen);
    $('lib-grid').replaceChildren(...on.map((p) => this.card(p)));
    $('lib-off').replaceChildren(...off.map((p) => this.card(p)));
    $('lib-on-title').hidden = !on.length;
    $('lib-on-title').textContent = t('groupOn', String(on.length));
    $('lib-off-title').hidden = !off.length;
    $('lib-off-title').textContent = t('groupOff', String(off.length));
    const ready = this.peers.filter((p) => p.screen).length;
    $('lib-sub').textContent = failed ? t('libFailed') : t('libCount', String(ready), String(this.peers.length));
    $('lib-sub').classList.toggle('bad', failed);
    $('lib-empty').hidden = list.length > 0 || failed;
    $('lib-empty-text').textContent = this.peers.length ? t('libNoMatch') : t('libEmpty');
    // With nothing to open, the instructions are what the page is for.
    if (!ready && !q && !failed) document.querySelector('.help').open = true;
  },
};

const OS_NAMES = { linux: 'Linux', darwin: 'macOS', windows: 'Windows', ios: 'iOS', android: 'Android' };

// ---------------------------------------------------------------- session

const stage = $('stage');
const canvas = $('screen');

// One connection to a screen, from the moment a device is chosen:
//
//   idle          no device is open
//   connecting    the socket is opening, or the RFB handshake runs
//   login         the device asks for a password
//   live          the picture is on the screen
//   reconnecting  a live connection broke; waiting to try again
//   failed        gave up; the reader decides what is next
//
// What the overlay shows follows from the state alone (showSession).
const SESSION_MOVES = {
  idle: ['connecting'],
  connecting: ['login', 'live', 'reconnecting', 'failed', 'idle'],
  login: ['connecting', 'idle'],
  live: ['reconnecting', 'failed', 'idle'],
  reconnecting: ['connecting', 'failed', 'idle'],
  failed: ['connecting', 'idle'],
};
// A handshake that has not finished by now will not.
const HANDSHAKE_MS = 20000;
let handshakeTimer = 0;

function showSession(state, prev, d) {
  clearTimeout(handshakeTimer);
  $('session').setAttribute('aria-busy', String(state === 'connecting' || state === 'reconnecting'));
  switch (state) {
    case 'connecting':
      // After a break the card keeps saying "reconnecting" instead of
      // flicking between two titles.
      overlay.busy(t(d.again ? 'reconnecting' : 'connecting'), session.title());
      handshakeTimer = setTimeout(() => {
        session.teardown();
        sessionState.to('failed', { title: t('unreachableTitle'), text: t('unreachableText'), retry: true, detail: t('timedOut') });
      }, HANDSHAKE_MS);
      break;
    case 'reconnecting':
      overlay.busy(t('reconnecting'), session.title());
      break;
    case 'login':
      overlay.login(d.needUser, d.rejected, d.mac);
      break;
    case 'failed':
      overlay.error(d.title, d.text, d.retry, d.detail);
      break;
    case 'live':
      overlay.hide();
      sound.resume();
      stage.focus({ preventScroll: true });
      break;
    default:
      overlay.hide();
  }
}
const sessionState = machine('session', SESSION_MOVES, 'idle', showSession);

const session = {
  peer: null, // null: this gateway's own screen
  ws: null,
  rfb: null,
  keyboard: null,
  // For the page's own checks and for the end-to-end tests.
  get state() {
    return sessionState.state;
  },
  get connected() {
    return sessionState.is('live');
  },
  retries: 0,
  retryTimer: 0,
  creds: new Map(),
  view: { mode: prefs.get('scale', 'fit'), zoom: 1, tx: 0, ty: 0, scale: 1 },
  buttons: 0,
  sticky: new Map(),
  remoteClipboard: '',
  lastLocalClipboard: null,
  clipboardDenied: false,
  meter: { frames: 0, bytes: 0, at: 0, slow: 0, fast: 0, fps: 0, kbps: 0 },
  auto: 6,

  open(peer) {
    this.peer = peer;
    this.retries = 0;
    library.hide();
    $('session').hidden = false;
    // Nothing of the previous device may show behind a login prompt.
    canvas.width = canvas.height = 1;
    stage.style.cursor = '';
    $('bar-back').hidden = !info.library;
    // A device's own page knows whether it takes files; for other
    // devices the answer comes with the first attempt.
    $('bar-file').hidden = !peer && !info.files;
    sound.reset(peer);
    $('bar-name').textContent = this.title();
    document.title = `${this.title()} · bamboo screens`;
    this.connect();
  },

  title() {
    if (!this.peer) return info.name || location.hostname;
    const p = library.peers.find((x) => x.ip === this.peer);
    return (p && p.name) || this.peer;
  },

  kind() {
    if (!this.peer) return 'bamboo';
    const p = library.peers.find((x) => x.ip === this.peer);
    return (p && p.screen) || 'vnc';
  },

  connect() {
    clearTimeout(this.retryTimer);
    this.teardown();
    sessionState.to('connecting', { again: sessionState.is('reconnecting') });
    const url = new URL('ws', location.href);
    url.protocol = url.protocol === 'https:' ? 'wss:' : 'ws:';
    if (this.peer) url.searchParams.set('peer', this.peer);
    const ws = new WebSocket(url);
    ws.binaryType = 'arraybuffer';
    this.ws = ws;
    let greeted = false;
    ws.onopen = () => ws.send(JSON.stringify(this.creds.get(this.peer) || { username: '', password: '' }));
    ws.onmessage = (e) => {
      if (ws !== this.ws) return;
      if (!greeted) {
        greeted = true;
        let st = { error: 'unreachable' };
        try {
          st = JSON.parse(e.data);
        } catch {
          // Not a gateway on the other end.
        }
        this.greeted(st);
        return;
      }
      if (this.rfb && e.data instanceof ArrayBuffer) {
        this.meter.bytes += e.data.byteLength;
        this.rfb.feed(new Uint8Array(e.data));
      }
    };
    ws.onclose = () => {
      if (ws !== this.ws) return;
      // A device that asked for a password or refused has said so
      // already; its closing the socket is not news.
      if (!sessionState.is('connecting', 'live')) return;
      if (!greeted) {
        this.teardown();
        return sessionState.to('failed', { title: t('unreachableTitle'), text: t('unreachableText'), retry: true });
      }
      this.lost();
    };
  },

  greeted(st) {
    if (st.ok) {
      this.start();
      return;
    }
    if (st.error === 'auth') {
      this.creds.delete(this.peer);
      sessionState.to('login', { needUser: st.needUsername, rejected: st.rejected, mac: this.kind() === 'mac' });
      return;
    }
    if (st.error === 'denied') {
      sessionState.to('failed', { title: t('deniedTitle'), text: t('deniedText'), retry: false, detail: st.detail });
      return;
    }
    sessionState.to('failed', { title: t('unreachableTitle'), text: t('unreachableText'), retry: true, detail: st.detail });
  },

  start() {
    const ws = this.ws;
    const rfb = new RFB(canvas, (data) => {
      if (ws.readyState === WebSocket.OPEN) ws.send(data);
    });
    this.rfb = rfb;
    rfb.viewOnly = !this.peer && !!info.viewOnly;
    this.applyQuality();
    rfb.addEventListener('ready', () => {
      if (rfb !== this.rfb) return;
      this.retries = 0;
      if (rfb.name && this.peer) $('bar-name').textContent = this.title();
      sessionState.to('live');
    });
    rfb.addEventListener('resize', () => this.layout());
    rfb.addEventListener('frame', () => this.onFrame());
    rfb.addEventListener('cursor', (e) => this.setCursor(e.detail));
    rfb.addEventListener('hostpointer', (e) => this.showHostPointer(e.detail));
    rfb.addEventListener('clipboard', (e) => this.fromDevice(e.detail));
    rfb.addEventListener('error', (e) => {
      if (rfb !== this.rfb) return;
      this.teardown();
      sessionState.to('failed', { title: t('errorTitle'), text: String((e.detail && e.detail.message) || e.detail), retry: true });
    });
    this.keyboard = new Keyboard(stage, (sym, down) => {
      rfb.key(sym, down);
      if (!down && !isModifier(sym)) this.releaseSticky();
    });
    this.keyboard.swapCommand = prefs.get('swapCmd', isMac) && this.kind() !== 'mac';
  },

  teardown() {
    sound.stop();
    if (this.keyboard) this.keyboard.destroy();
    this.keyboard = null;
    if (this.rfb) this.rfb.close();
    this.rfb = null;
    if (this.ws) {
      const ws = this.ws;
      this.ws = null;
      ws.onclose = ws.onmessage = null;
      ws.close();
    }
    this.buttons = 0;
    this.sticky.clear();
    document.querySelectorAll('[data-sticky]').forEach((b) => b.setAttribute('aria-pressed', 'false'));
  },

  lost() {
    this.teardown();
    if (this.retries >= 5) return sessionState.to('failed', { title: t('lostTitle'), text: t('lostText'), retry: true });
    const wait = Math.min(8000, 500 * 2 ** this.retries++);
    sessionState.to('reconnecting');
    this.retryTimer = setTimeout(() => this.connect(), wait);
  },

  close() {
    clearTimeout(this.retryTimer);
    this.teardown();
    if (!sessionState.is('idle')) sessionState.to('idle');
    overlay.hide();
    closePops();
    if (document.fullscreenElement) document.exitFullscreen().catch(() => {});
  },

  // -- picture

  layout() {
    if (!this.rfb || !this.rfb.width) return;
    const v = this.view;
    const sw = stage.clientWidth;
    const sh = stage.clientHeight;
    const w = this.rfb.width;
    const h = this.rfb.height;
    const fit = Math.min(sw / w, sh / h);
    const base = v.mode === 'fit' ? fit : 1 / (window.devicePixelRatio || 1);
    v.zoom = Math.max(1, Math.min(8, v.zoom));
    v.scale = base * v.zoom;
    const cw = w * v.scale;
    const ch = h * v.scale;
    // Centre a picture smaller than the stage; keep a larger one
    // from being dragged off it.
    v.tx = cw <= sw ? (sw - cw) / 2 : Math.max(sw - cw, Math.min(0, v.tx));
    v.ty = ch <= sh ? (sh - ch) / 2 : Math.max(sh - ch, Math.min(0, v.ty));
    canvas.style.transform = `translate(${v.tx}px, ${v.ty}px) scale(${v.scale})`;
    canvas.classList.toggle('crisp', v.scale * (window.devicePixelRatio || 1) >= 2);
    for (const b of $('view-scale').children) b.setAttribute('aria-checked', String(b.dataset.scale === v.mode));
  },

  toRemote(clientX, clientY) {
    const r = stage.getBoundingClientRect();
    const v = this.view;
    return [(clientX - r.left - v.tx) / v.scale, (clientY - r.top - v.ty) / v.scale];
  },

  zoomAt(clientX, clientY, factor) {
    const v = this.view;
    const [rx, ry] = this.toRemote(clientX, clientY);
    v.zoom = Math.max(1, Math.min(8, v.zoom * factor));
    this.layout();
    const r = stage.getBoundingClientRect();
    v.tx = clientX - r.left - rx * v.scale;
    v.ty = clientY - r.top - ry * v.scale;
    this.layout();
  },

  setCursor(c) {
    if (!c) {
      stage.style.cursor = 'none';
      return;
    }
    const tmp = document.createElement('canvas');
    tmp.width = c.image.width;
    tmp.height = c.image.height;
    tmp.getContext('2d').putImageData(c.image, 0, 0);
    // Browsers refuse cursors larger than 128 px and fall back.
    stage.style.cursor = `url(${tmp.toDataURL()}) ${Math.min(c.hotX, 127)} ${Math.min(c.hotY, 127)}, default`;
  },

  showHostPointer({ x, y }) {
    const el = $('host-pointer');
    const v = this.view;
    el.style.left = `${v.tx + x * v.scale}px`;
    el.style.top = `${v.ty + y * v.scale}px`;
    el.hidden = false;
    clearTimeout(this.hostPointerTimer);
    this.hostPointerTimer = setTimeout(() => (el.hidden = true), 1200);
  },

  onFrame() {
    const m = this.meter;
    m.frames++;
    const ms = this.rfb.stats.lastFrameMs;
    if (ms > 90) m.slow++;
    else if (ms < 30) m.fast++;
    const now = performance.now();
    if (now - m.at < 1000) return;
    const dt = (now - m.at) / 1000;
    m.fps = m.frames / dt;
    m.kbps = (m.bytes * 8) / 1000 / dt;
    // Automatic quality: frames that take long to arrive mean the
    // link is the limit, so trade detail for speed, and back.
    if (prefs.get('quality', 'auto') === 'auto' && m.frames >= 3) {
      if (m.slow > m.frames / 2 && this.auto > 2) this.auto--;
      else if (m.fast > m.frames * 0.8 && this.auto < 8) this.auto++;
      this.rfb.setQuality(this.auto);
    }
    m.frames = m.bytes = m.slow = m.fast = 0;
    m.at = now;
    this.showStats();
  },

  showStats() {
    if (!this.rfb) return;
    const m = this.meter;
    const rate = m.kbps >= 1000 ? `${(m.kbps / 1000).toFixed(1)} Mb/s` : `${Math.round(m.kbps)} kb/s`;
    $('bar-rate').textContent = `${Math.round(m.fps)} fps · ${rate}`;
    $('bar-stats').title = `${this.rfb.width}×${this.rfb.height}`;
    $('view-stats').textContent = `${this.rfb.width}×${this.rfb.height} · ${Math.round(m.fps)} fps · ${rate}`;
    // Amber while the link cannot keep up with the picture.
    $('bar-health').classList.toggle('slow', this.auto <= 3 && prefs.get('quality', 'auto') === 'auto');
  },

  applyQuality() {
    if (!this.rfb) return;
    const q = prefs.get('quality', 'auto');
    const map = { low: 2, medium: 5, high: 8, lossless: -1 };
    this.rfb.setQuality(q === 'auto' ? this.auto : map[q]);
  },

  // -- input

  pointer(clientX, clientY, buttons) {
    if (!this.rfb) return;
    const [x, y] = this.toRemote(clientX, clientY);
    this.buttons = buttons;
    this.rfb.pointer(x, y, buttons);
  },

  click(clientX, clientY, mask) {
    this.pointer(clientX, clientY, 0);
    this.pointer(clientX, clientY, mask);
    this.pointer(clientX, clientY, 0);
  },

  toggleSticky(name, button) {
    if (!this.rfb) return;
    const sym = { Control: KEYSYM.Control, Alt: KEYSYM.Alt, Shift: KEYSYM.Shift, Super: KEYSYM.Super }[name];
    if (this.sticky.has(sym)) {
      this.sticky.delete(sym);
      this.rfb.key(sym, false);
      button.setAttribute('aria-pressed', 'false');
    } else {
      this.sticky.set(sym, button);
      this.rfb.key(sym, true);
      button.setAttribute('aria-pressed', 'true');
    }
  },

  releaseSticky() {
    for (const [sym, button] of this.sticky) {
      if (this.rfb) this.rfb.key(sym, false);
      button.setAttribute('aria-pressed', 'false');
    }
    this.sticky.clear();
  },

  tap(...syms) {
    if (!this.rfb) return;
    for (const s of syms) this.rfb.key(s, true);
    for (const s of syms.reverse()) this.rfb.key(s, false);
    this.releaseSticky();
  },

  type(text) {
    if (!this.rfb) return;
    for (const ch of text) {
      const sym = charKeysym(ch.codePointAt(0));
      this.rfb.key(sym, true);
      this.rfb.key(sym, false);
    }
    this.releaseSticky();
  },

  // -- clipboard

  fromDevice(text) {
    this.remoteClipboard = text;
    this.lastLocalClipboard = text;
    $('clip-text').value = text;
    if (navigator.clipboard && window.isSecureContext && document.hasFocus()) {
      navigator.clipboard.writeText(text).then(
        () => toast(t('clipCopied')),
        () => toast(t('clipReceived')),
      );
    } else {
      toast(t('clipReceived'));
    }
  },

  // pullLocal offers this computer's clipboard to the device when it
  // changed. Browsers allow the read only on a secure page, and ask
  // the person once.
  async pullLocal() {
    if (!this.rfb || this.clipboardDenied || !window.isSecureContext) return;
    if (!navigator.clipboard || !navigator.clipboard.readText) return;
    try {
      const text = await navigator.clipboard.readText();
      if (text && text !== this.lastLocalClipboard && this.rfb) {
        this.lastLocalClipboard = text;
        this.rfb.setClipboard(text);
      }
    } catch (err) {
      if (err && err.name === 'NotAllowedError' && document.hasFocus()) this.clipboardDenied = true;
    }
  },
};

function isModifier(sym) {
  return sym >= 0xffe1 && sym <= 0xffee;
}

// ---------------------------------------------------------------- overlay

const overlay = {
  show(title, text, { spin = false, login = false, retry = false, back = false } = {}) {
    $('overlay').hidden = false;
    $('overlay-spin').hidden = !spin;
    $('overlay-lock').hidden = !login;
    $('overlay-warn').hidden = spin || login;
    $('overlay-title').textContent = title;
    $('overlay-text').textContent = text;
    $('overlay-text').hidden = !text;
    $('overlay-detail').hidden = true;
    $('login').hidden = !login;
    $('overlay-retry').hidden = !retry;
    $('overlay-back').hidden = !back;
  },
  busy(title, text) {
    this.show(title, text, { spin: true, back: info.library });
  },
  // error says what went wrong in the reader's language; detail is
  // the device's or the gateway's own word for it, shown small.
  error(title, text, retry, detail = '') {
    this.show(title, text, { retry, back: info.library });
    $('overlay-detail').textContent = detail;
    $('overlay-detail').hidden = !detail;
    if (retry) $('overlay-retry').focus();
  },
  login(needUser, rejected, mac) {
    const text = rejected ? t('loginRejected') : mac ? t('loginMac') : needUser ? t('loginUser') : t('loginPass');
    this.show(t('loginTitle', session.title()), text, { login: true, back: info.library });
    $('login-user').hidden = !needUser;
    $('login-pass').value = '';
    (needUser && !$('login-user').value ? $('login-user') : $('login-pass')).focus();
  },
  hide() {
    $('overlay').hidden = true;
  },
};

let toastTimer = 0;
function toast(text) {
  const el = $('toast');
  el.textContent = text;
  el.hidden = false;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => (el.hidden = true), 2200);
}

// Each panel hangs under the toolbar button that opens it.
const POPS = {
  'view-pop': 'bar-view',
  'keys-pop': 'bar-keys',
  'clip-pop': 'bar-clip',
  'files-pop': 'bar-file',
  'more-pop': 'bar-more',
};

function closePops(except) {
  for (const [id, button] of Object.entries(POPS)) {
    if (id === except) continue;
    $(id).hidden = true;
    $(button).setAttribute('aria-expanded', 'false');
  }
}

function placePop(id) {
  const pop = $(id);
  if (pop.hidden) return;
  const b = $(POPS[id]).getBoundingClientRect();
  const bar = $('bar').getBoundingClientRect();
  const w = pop.offsetWidth;
  const left = Math.max(8, Math.min(window.innerWidth - w - 8, b.left + b.width / 2 - w / 2));
  pop.style.left = `${left}px`;
  pop.style.top = `${bar.bottom + 8}px`;
}

function togglePop(id) {
  closePops(id);
  $(id).hidden = !$(id).hidden;
  $(POPS[id]).setAttribute('aria-expanded', String(!$(id).hidden));
  placePop(id);
  if ($(id).hidden) stage.focus({ preventScroll: true });
}

// ---------------------------------------------------------------- pointer

// RFB button bits: left 1, middle 2, right 4. DOM buttons: left 1,
// right 2, middle 4.
function mask(domButtons) {
  return (domButtons & 1) | ((domButtons & 4) >> 1) | ((domButtons & 2) << 1);
}

let moveQueued = null;
function queueMove(e) {
  const first = !moveQueued;
  moveQueued = { x: e.clientX, y: e.clientY, buttons: mask(e.buttons) };
  if (first) {
    requestAnimationFrame(() => {
      const m = moveQueued;
      moveQueued = null;
      if (m) session.pointer(m.x, m.y, m.buttons);
    });
  }
}

function flushMove() {
  if (!moveQueued) return;
  const m = moveQueued;
  moveQueued = null;
  session.pointer(m.x, m.y, m.buttons);
}

stage.addEventListener('pointerdown', (e) => {
  if (e.pointerType === 'touch') return;
  closePops();
  stage.focus({ preventScroll: true });
  stage.setPointerCapture(e.pointerId);
  flushMove();
  session.pointer(e.clientX, e.clientY, mask(e.buttons));
  e.preventDefault();
});
stage.addEventListener('pointermove', (e) => {
  if (e.pointerType === 'touch') return;
  queueMove(e);
});
stage.addEventListener('pointerup', (e) => {
  if (e.pointerType === 'touch') return;
  flushMove();
  session.pointer(e.clientX, e.clientY, mask(e.buttons));
  session.pullLocal();
});
stage.addEventListener('pointercancel', (e) => {
  if (e.pointerType !== 'touch') session.pointer(e.clientX, e.clientY, 0);
});
stage.addEventListener('contextmenu', (e) => e.preventDefault());

let wheelX = 0;
let wheelY = 0;
stage.addEventListener(
  'wheel',
  (e) => {
    e.preventDefault();
    if (e.ctrlKey && session.view.mode === 'fit') {
      // A trackpad pinch arrives as a wheel event with Ctrl set.
      session.zoomAt(e.clientX, e.clientY, Math.exp(-e.deltaY / 100));
      return;
    }
    const unit = e.deltaMode === 1 ? 40 : e.deltaMode === 2 ? 400 : 1;
    wheelX += e.deltaX * unit;
    wheelY += e.deltaY * unit;
    scrollSteps(e.clientX, e.clientY, 50);
  },
  { passive: false },
);

// scrollSteps turns accumulated scroll distance into wheel clicks:
// buttons 4/5 vertical, 6/7 horizontal.
function scrollSteps(x, y, step) {
  let budget = 12;
  const held = session.buttons;
  const emit = (bit) => {
    session.pointer(x, y, held | bit);
    session.pointer(x, y, held);
    budget--;
  };
  while (Math.abs(wheelY) >= step && budget > 0) {
    emit(wheelY < 0 ? 8 : 16);
    wheelY -= Math.sign(wheelY) * step;
  }
  while (Math.abs(wheelX) >= step && budget > 0) {
    emit(wheelX < 0 ? 32 : 64);
    wheelX -= Math.sign(wheelX) * step;
  }
  if (budget === 0) wheelX = wheelY = 0;
}

// ---------------------------------------------------------------- touch
//
// One finger: tap to click, hold to right-click, drag to drag.
// Two fingers: tap to right-click, slide to scroll, pinch to zoom
// (and slide to pan while zoomed).

const touch = {
  mode: '',
  startX: 0,
  startY: 0,
  lastX: 0,
  lastY: 0,
  dist: 0,
  moved: false,
  holdTimer: 0,
  startedAt: 0,
};

function centre(ts) {
  return [(ts[0].clientX + ts[1].clientX) / 2, (ts[0].clientY + ts[1].clientY) / 2];
}

function spread(ts) {
  return Math.hypot(ts[0].clientX - ts[1].clientX, ts[0].clientY - ts[1].clientY);
}

stage.addEventListener(
  'touchstart',
  (e) => {
    e.preventDefault();
    closePops();
    clearTimeout(touch.holdTimer);
    const ts = e.touches;
    touch.startedAt = performance.now();
    touch.moved = false;
    if (ts.length === 1) {
      touch.mode = 'one';
      touch.startX = touch.lastX = ts[0].clientX;
      touch.startY = touch.lastY = ts[0].clientY;
      session.pointer(touch.startX, touch.startY, 0);
      touch.holdTimer = setTimeout(() => {
        if (touch.mode !== 'one' || touch.moved) return;
        touch.mode = 'held';
        session.click(touch.startX, touch.startY, 4);
        if (navigator.vibrate) navigator.vibrate(10);
      }, 550);
    } else if (ts.length === 2) {
      if (touch.mode === 'drag') session.pointer(touch.lastX, touch.lastY, 0);
      touch.mode = 'two';
      [touch.startX, touch.startY] = centre(ts);
      touch.lastX = touch.startX;
      touch.lastY = touch.startY;
      touch.dist = spread(ts);
    } else {
      touch.mode = 'many';
    }
  },
  { passive: false },
);

stage.addEventListener(
  'touchmove',
  (e) => {
    e.preventDefault();
    const ts = e.touches;
    if (ts.length === 1 && (touch.mode === 'one' || touch.mode === 'drag')) {
      const x = ts[0].clientX;
      const y = ts[0].clientY;
      if (touch.mode === 'one' && Math.hypot(x - touch.startX, y - touch.startY) > 8) {
        touch.moved = true;
        touch.mode = 'drag';
        clearTimeout(touch.holdTimer);
        session.pointer(touch.startX, touch.startY, 1);
      }
      if (touch.mode === 'drag') session.pointer(x, y, 1);
      touch.lastX = x;
      touch.lastY = y;
      return;
    }
    if (ts.length !== 2 || !['two', 'zoom', 'scroll'].includes(touch.mode)) return;
    const [cx, cy] = centre(ts);
    const d = spread(ts);
    if (touch.mode === 'two') {
      if (Math.abs(d / touch.dist - 1) > 0.1) touch.mode = 'zoom';
      else if (Math.hypot(cx - touch.startX, cy - touch.startY) > 10) {
        touch.mode = session.view.zoom > 1.01 ? 'zoom' : 'scroll';
      } else return;
      touch.moved = true;
    }
    if (touch.mode === 'zoom') {
      session.view.tx += cx - touch.lastX;
      session.view.ty += cy - touch.lastY;
      session.zoomAt(cx, cy, d / touch.dist);
      touch.dist = d;
    } else {
      // Content follows the fingers, as on a phone.
      wheelX -= (cx - touch.lastX) * 2;
      wheelY -= (cy - touch.lastY) * 2;
      scrollSteps(touch.startX, touch.startY, 30);
    }
    touch.lastX = cx;
    touch.lastY = cy;
  },
  { passive: false },
);

function touchEnd(e) {
  e.preventDefault();
  clearTimeout(touch.holdTimer);
  if (e.touches.length > 0) {
    // Lifting one of two fingers ends the gesture; the other must
    // not turn into a drag.
    if (touch.mode !== 'one' && touch.mode !== 'drag') touch.wasTwo = touch.mode;
    if (touch.mode === 'two' && !touch.moved) touch.mode = 'twotap';
    else if (touch.mode !== 'twotap') touch.mode = 'done';
    return;
  }
  const quick = performance.now() - touch.startedAt < 400;
  if (touch.mode === 'one') session.click(touch.startX, touch.startY, 1);
  else if (touch.mode === 'drag') session.pointer(touch.lastX, touch.lastY, 0);
  else if ((touch.mode === 'twotap' || (touch.mode === 'two' && !touch.moved)) && quick) {
    session.click(touch.startX, touch.startY, 4);
  }
  touch.mode = '';
  if (e.type === 'touchend') session.pullLocal();
}
stage.addEventListener('touchend', touchEnd, { passive: false });
stage.addEventListener('touchcancel', touchEnd, { passive: false });

// ---------------------------------------------------------------- soft keyboard

const soft = $('soft-kbd');
let composing = false;
soft.addEventListener('compositionstart', () => (composing = true));
soft.addEventListener('compositionend', (e) => {
  composing = false;
  if (e.data) session.type(e.data);
  soft.value = '';
});
soft.addEventListener('input', (e) => {
  if (composing || e.isComposing) return;
  if (e.inputType === 'deleteContentBackward') session.tap(KEYSYM.BackSpace);
  else if (e.inputType === 'insertLineBreak' || e.inputType === 'insertParagraph') session.tap(KEYSYM.Return);
  else if (e.data) session.type(e.data);
  soft.value = '';
});
soft.addEventListener('keydown', (e) => {
  // Keys with a name go out as keys; text arrives through input.
  const named = { Backspace: KEYSYM.BackSpace, Enter: KEYSYM.Return, Tab: KEYSYM.Tab, Escape: KEYSYM.Escape };
  const arrows = { ArrowLeft: 0xff51, ArrowUp: 0xff52, ArrowRight: 0xff53, ArrowDown: 0xff54 };
  const sym = named[e.key] || arrows[e.key];
  if (!sym || e.isComposing) return;
  e.preventDefault();
  session.tap(sym);
});

// ---------------------------------------------------------------- controls

$('bar-back').addEventListener('click', () => (location.hash = ''));
$('overlay-back').addEventListener('click', () => (location.hash = ''));
$('overlay-retry').addEventListener('click', () => {
  session.retries = 0;
  session.connect();
});
$('login').addEventListener('submit', (e) => {
  e.preventDefault();
  session.creds.set(session.peer, { username: $('login-user').value, password: $('login-pass').value });
  $('login-pass').value = '';
  session.connect();
});

$('bar-view').addEventListener('click', () => togglePop('view-pop'));
$('view-full').addEventListener('click', () => {
  closePops();
  $('bar-full').click();
});
$('view-scale').addEventListener('click', (e) => {
  const b = e.target.closest('button');
  if (!b) return;
  const v = session.view;
  v.mode = b.dataset.scale;
  v.zoom = 1;
  prefs.set('scale', v.mode);
  session.layout();
});
function showQuality() {
  const q = prefs.get('quality', 'auto');
  for (const b of $('view-quality').children) b.setAttribute('aria-checked', String(b.dataset.q === q));
}
$('view-quality').addEventListener('click', (e) => {
  const b = e.target.closest('button');
  if (!b) return;
  prefs.set('quality', b.dataset.q);
  showQuality();
  session.applyQuality();
});
// A click on the picture puts a panel away.
stage.addEventListener('pointerdown', () => closePops(), true);
$('bar-keys').addEventListener('click', () => togglePop('keys-pop'));

// A narrow toolbar has room for five buttons of a finger's width, not
// nine. The ones used all the time stay (back, keyboard, keys, hide);
// Display, Clipboard, Files and Sound move behind "More". Each row
// there stands for its toolbar button — same name, same availability,
// same pressed state — and presses it, so there is one behaviour, not
// two. Which of the two is on screen is the style sheet's decision.
function syncMore() {
  for (const row of $('more-pop').querySelectorAll('[data-for]')) {
    const target = $(row.dataset.for);
    row.hidden = target.hidden;
    row.textContent = target.getAttribute('aria-label') || '';
    if (target.hasAttribute('aria-pressed')) {
      row.setAttribute('role', 'menuitemcheckbox');
      row.setAttribute('aria-checked', target.getAttribute('aria-pressed'));
      row.setAttribute('aria-pressed', target.getAttribute('aria-pressed'));
    }
  }
}
$('bar-more').addEventListener('click', () => {
  syncMore();
  togglePop('more-pop');
});
$('more-pop').addEventListener('click', (e) => {
  const row = e.target.closest('[data-for]');
  if (!row) return;
  closePops();
  $(row.dataset.for).click();
});
$('bar-clip').addEventListener('click', () => {
  togglePop('clip-pop');
  if (!$('clip-pop').hidden) $('clip-text').focus();
});
$('bar-kbd').addEventListener('click', () => {
  closePops();
  soft.focus({ preventScroll: true });
});
$('bar-full').addEventListener('click', async () => {
  if (document.fullscreenElement) {
    await document.exitFullscreen().catch(() => {});
    return;
  }
  try {
    await $('session').requestFullscreen({ navigationUI: 'hide' });
    // With the keyboard locked, Esc, Alt-Tab and the Super key
    // reach the device. Holding Esc still leaves full screen.
    if (navigator.keyboard && navigator.keyboard.lock) await navigator.keyboard.lock().catch(() => {});
    toast(t('fullHint'));
  } catch {
    toast(t('fullUnavailable'));
  }
  stage.focus({ preventScroll: true });
});
document.addEventListener('fullscreenchange', () => {
  if (!document.fullscreenElement && navigator.keyboard && navigator.keyboard.unlock) navigator.keyboard.unlock();
  label('bar-full', document.fullscreenElement ? t('fullExit') : t('full'));
  $('view-full').textContent = document.fullscreenElement ? t('fullExit') : t('full');
  session.layout();
});

function setPinned(pinned) {
  $('bar').classList.toggle('hidden', !pinned);
  $('bar-show').hidden = pinned;
  $('session').classList.toggle('pinned', pinned);
  session.layout();
  if (!pinned) closePops();
  prefs.set('bar', pinned);
}
$('bar-pin').addEventListener('click', () => {
  setPinned(false);
  stage.focus({ preventScroll: true });
});
$('bar-show').addEventListener('click', () => setPinned(true));

$('keys-pop').addEventListener('click', (e) => {
  const b = e.target.closest('button');
  if (!b) return;
  if (b.dataset.sticky) return session.toggleSticky(b.dataset.sticky, b);
  if (b.dataset.chord === 'ctrl-alt-del') session.tap(KEYSYM.Control, KEYSYM.Alt, KEYSYM.Delete);
  else if (b.dataset.key) session.tap(KEYSYM[b.dataset.key]);
  if (!coarse) stage.focus({ preventScroll: true });
});
$('opt-cmd').addEventListener('change', (e) => {
  prefs.set('swapCmd', e.target.checked);
  if (session.keyboard) session.keyboard.swapCommand = e.target.checked && session.kind() !== 'mac';
});

$('clip-send').addEventListener('click', () => {
  const text = $('clip-text').value;
  if (!session.rfb || !text) return;
  session.lastLocalClipboard = text;
  session.rfb.pendingClipboard = null;
  session.rfb.setClipboard(text);
  toast(t('clipSent'));
});
$('clip-type').addEventListener('click', () => {
  session.type($('clip-text').value);
  closePops();
  stage.focus({ preventScroll: true });
});
$('clip-copy').addEventListener('click', async () => {
  const el = $('clip-text');
  try {
    await navigator.clipboard.writeText(el.value);
  } catch {
    el.select();
    document.execCommand('copy');
  }
  toast(t('clipCopied'));
});

// Files: dropped on the picture or picked with the button, they are
// saved in the device user's Downloads folder.
async function sendFiles(files) {
  for (const f of files) {
    toast(t('fileSending', f.name));
    const q = new URLSearchParams({ name: f.name });
    if (session.peer) q.set('peer', session.peer);
    const headers = fileHeaders();
    try {
      const res = await fetch(`api/files?${q}`, { method: 'POST', body: f, headers });
      const out = await res.json().catch(() => ({}));
      if (!res.ok) throw new Error(res.status === 403 || res.status === 502 ? t('fileRefused') : out.error || String(res.status));
      toast(t('fileSent', out.name));
      if (!$('files-pop').hidden) listFiles();
    } catch (err) {
      toast(t('fileFailed', f.name, err.message));
      return;
    }
  }
}

// fileHeaders are what the device asks of a request about files.
function fileHeaders() {
  const headers = { 'X-Bamboo-Screens': '1' };
  const cred = session.creds.get(session.peer);
  if (cred && cred.password) headers['X-Bamboo-Screen-Password'] = cred.password;
  return headers;
}

function fileSize(n) {
  const units = ['B', 'KB', 'MB', 'GB'];
  let i = 0;
  while (n >= 1024 && i < units.length - 1) {
    n /= 1024;
    i++;
  }
  return `${i && n < 10 ? n.toFixed(1) : Math.round(n)} ${units[i]}`;
}

// listFiles shows what is in the device's files folder.
async function listFiles() {
  const list = $('files-list');
  const peer = session.peer;
  $('files-label').textContent = t('filesLoading');
  list.replaceChildren();
  let files = null;
  try {
    const q = new URLSearchParams();
    if (peer) q.set('peer', peer);
    const res = await fetch(`api/files/list?${q}`, { headers: fileHeaders() });
    if (res.ok) files = (await res.json()).files || [];
  } catch {
    // shown below
  }
  if (peer !== session.peer) return;
  if (!files) {
    $('files-label').textContent = t('filesNone');
    return;
  }
  $('files-label').textContent = files.length ? t('filesLabel', session.title()) : t('filesEmpty');
  for (const f of files) {
    const b = document.createElement('button');
    b.type = 'button';
    b.title = t('filesGet', f.name);
    const name = document.createElement('span');
    name.className = 'name';
    name.textContent = f.name;
    const size = document.createElement('span');
    size.className = 'size';
    size.textContent = fileSize(f.bytes);
    b.append(name, size);
    b.insertAdjacentHTML('beforeend', '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M12 4v11M7 11l5 5 5-5M5 20h14"/></svg>');
    b.addEventListener('click', () => getFile(f.name));
    const li = document.createElement('li');
    li.append(b);
    list.append(li);
  }
}

// getFile asks for a one-time link to a file and lets the browser
// save it, so a large file is never held in memory here.
async function getFile(name) {
  try {
    const q = new URLSearchParams({ name });
    if (session.peer) q.set('peer', session.peer);
    const res = await fetch(`api/files/ticket?${q}`, { method: 'POST', headers: fileHeaders() });
    const out = await res.json();
    if (!res.ok || !out.ticket) throw new Error(out.error || String(res.status));
    const get = new URLSearchParams({ ticket: out.ticket });
    if (session.peer) get.set('peer', session.peer);
    const a = document.createElement('a');
    a.href = `api/files/get?${get}`;
    a.download = name;
    document.body.append(a);
    a.click();
    a.remove();
  } catch {
    toast(t('filesGetFailed', name));
  }
}

const hasFiles = (e) => e.dataTransfer && Array.from(e.dataTransfer.types || []).includes('Files');
let dragDepth = 0;
$('session').addEventListener('dragenter', (e) => {
  if (!hasFiles(e) || !session.connected) return;
  e.preventDefault();
  dragDepth++;
  $('drop-hint').textContent = t('fileDrop', session.title());
  $('drop-hint').hidden = false;
});
$('session').addEventListener('dragover', (e) => {
  if (hasFiles(e)) e.preventDefault();
});
$('session').addEventListener('dragleave', () => {
  dragDepth = Math.max(0, dragDepth - 1);
  if (!dragDepth) $('drop-hint').hidden = true;
});
$('session').addEventListener('drop', (e) => {
  if (!hasFiles(e)) return;
  e.preventDefault();
  dragDepth = 0;
  $('drop-hint').hidden = true;
  if (session.connected) sendFiles(Array.from(e.dataTransfer.files));
});
$('bar-file').addEventListener('click', () => {
  togglePop('files-pop');
  if (!$('files-pop').hidden) listFiles();
});
$('files-send').addEventListener('click', () => $('file-input').click());
$('files-refresh').addEventListener('click', () => listFiles());
$('file-input').addEventListener('change', (e) => {
  sendFiles(Array.from(e.target.files));
  e.target.value = '';
});

// Sound: off until the button is pressed, because browsers allow
// sound only after a click. The choice is kept, so the next session
// starts with sound when the browser lets it (at the latest with the
// first click or key).
const sound = {
  player: null,
  // off → starting → on; a failed start and a stop both end at off.
  state: machine('sound', { off: ['starting'], starting: ['on', 'off'], on: ['off'] }, 'off'),
  none: new Set(), // devices that answered that they send no sound
  retries: 0,
  timer: 0,

  // reset prepares the button for a session. A device's own page
  // knows whether it sends sound; for other devices the answer comes
  // with the first attempt.
  reset(peer) {
    $('bar-audio').hidden = peer ? this.none.has(peer) : !info.audio;
    this.retries = 0;
    this.render();
  },

  render() {
    const b = $('bar-audio');
    b.setAttribute('aria-pressed', String(!this.state.is('off')));
    b.setAttribute('aria-busy', String(this.state.is('starting')));
    b.title = this.state.is('off') ? t('audioTurnOn') : t('audioTurnOff');
  },

  // resume starts the sound of a new connection when it was left on.
  resume() {
    if (prefs.get('audio', false) && !$('bar-audio').hidden) this.start();
  },

  async start() {
    this.stop();
    const peer = session.peer;
    const p = new AudioPlayer();
    this.player = p;
    this.state.to('starting');
    this.render();
    p.onend = () => {
      if (this.player !== p) return;
      this.stop();
      // The stream ended but the screen is still there: try again a
      // few times, then leave the button off.
      if (!session.connected || this.retries >= 3) return toast(t('audioLost'));
      this.retries++;
      this.timer = setTimeout(() => this.start(), 1500);
    };
    const st = await p.start(peer, session.creds.get(peer));
    if (this.player !== p) return;
    if (st.ok) {
      this.retries = 0;
      this.state.to('on');
      this.render();
      return;
    }
    this.stop();
    if (st.error === 'noaudio') {
      this.none.add(peer);
      $('bar-audio').hidden = true;
      toast(t('audioNone'));
    } else if (st.error === 'unsupported') {
      toast(t('audioUnsupported'));
    } else {
      toast(t('audioFailed', st.detail || st.error || ''));
    }
  },

  stop() {
    clearTimeout(this.timer);
    if (this.player) this.player.stop();
    this.player = null;
    if (!this.state.is('off')) this.state.to('off');
    this.render();
  },
};
$('bar-audio').addEventListener('click', () => {
  const on = !sound.player;
  prefs.set('audio', on);
  sound.retries = 0;
  if (on) sound.start();
  else sound.stop();
  stage.focus({ preventScroll: true });
});
// For the end-to-end tests: what the player received and played.
Object.defineProperty(session, 'audioStats', { get: () => (sound.player ? sound.player.stats : null) });

$('lib-search').addEventListener('input', () => library.render());
$('lib-search').addEventListener('keydown', (e) => {
  if (e.key === 'Enter') {
    const first = document.querySelector('#lib-grid .device') || document.querySelector('#lib-off .device');
    if (first) first.click();
  } else if (e.key === 'Escape') {
    e.target.value = '';
    library.render();
  }
});
$('lib-refresh').addEventListener('click', async () => {
  const b = $('lib-refresh');
  b.classList.add('busy');
  library.thumbs.forEach((v) => (v.at = 0));
  await library.load();
  setTimeout(() => b.classList.remove('busy'), 400);
});
// "/" starts a search from anywhere in the library.
document.addEventListener('keydown', (e) => {
  if (e.key !== '/' || $('library').hidden || e.target === $('lib-search') || e.ctrlKey || e.metaKey || e.altKey) return;
  e.preventDefault();
  $('lib-search').focus();
});

window.addEventListener('resize', () => {
  session.layout();
  for (const id of Object.keys(POPS)) placePop(id);
});
window.addEventListener('focus', () => session.pullLocal());
if (window.visualViewport) window.visualViewport.addEventListener('resize', () => session.layout());

// ---------------------------------------------------------------- boot

// label names a toolbar button: the text beside its icon, which a
// narrow window hides, and the name a pointer or a screen reader gets.
function label(id, text) {
  const b = $(id);
  b.querySelector('.label').textContent = text;
  b.title = text;
  b.setAttribute('aria-label', text);
}

function applyStrings() {
  document.documentElement.lang = lang === 'zh' ? 'zh-Hant' : 'en';
  $('lib-refresh').title = t('refresh');
  $('lib-refresh').setAttribute('aria-label', t('refresh'));
  $('lib-search').placeholder = t('search');
  $('help-title').textContent = t('helpTitle');
  $('help-body').innerHTML = t('helpBody');
  label('bar-keys', t('keys'));
  label('bar-clip', t('clipboard'));
  label('bar-file', t('file'));
  $('files-send').textContent = t('filesSend');
  $('files-refresh').textContent = t('filesRefresh');
  label('bar-audio', t('audio'));
  label('bar-kbd', t('keyboard'));
  label('bar-more', t('more'));
  label('bar-full', t('full'));
  $('bar-back').title = t('back');
  $('bar-pin').title = t('hideBar');
  $('bar-show').title = t('showBar');
  $('opt-cmd-label').textContent = t('swapCmd');
  $('clip-label').textContent = t('clipLabel');
  $('clip-send').textContent = t('clipSend');
  $('clip-type').textContent = t('clipType');
  $('clip-copy').textContent = t('clipCopy');
  $('login-user').placeholder = t('username');
  $('login-pass').placeholder = t('password');
  $('login').querySelector('button').textContent = t('connect');
  $('overlay-retry').textContent = t('retry');
  $('overlay-back').textContent = t('allScreens');
  label('bar-view', t('view'));
  $('view-quality-label').textContent = t('quality');
  $('view-scale-label').textContent = t('scaleLabel');
  for (const q of ['auto', 'low', 'medium', 'high', 'lossless']) {
    const b = document.createElement('button');
    b.type = 'button';
    b.dataset.q = q;
    b.setAttribute('role', 'radio');
    b.textContent = t(`q_${q}`);
    $('view-quality').append(b);
  }
  showQuality();
  for (const b of $('view-scale').children) b.textContent = t(b.dataset.scale === 'fit' ? 'scaleFit' : 'scaleActual');
  $('opt-cmd').checked = prefs.get('swapCmd', isMac);
  $('opt-cmd').closest('label').hidden = !isMac;
  $('bar-kbd').hidden = !coarse;
  $('bar-full').hidden = !document.fullscreenEnabled;
  $('view-full').hidden = !document.fullscreenEnabled;
  $('view-full').textContent = t('full');
  setPinned(prefs.get('bar', true));
}

function route() {
  const m = /^#peer=([^&]+)/.exec(location.hash);
  session.close();
  if (m && info.library) return session.open(decodeURIComponent(m[1]));
  if (info.library) return library.show();
  session.open(null);
}

async function boot() {
  applyStrings();
  try {
    const res = await fetch('api/info', { cache: 'no-store' });
    info = await res.json();
  } catch {
    // Keep the defaults: try this device's own screen.
  }
  // A link straight to a device needs the list for its name and
  // kind; the library itself is painted at once and filled in after.
  if (info.library && /^#peer=/.test(location.hash)) await library.load();
  window.addEventListener('hashchange', route);
  route();
}

boot();

// Exposed for the end-to-end tests.
window.__screens = session;
