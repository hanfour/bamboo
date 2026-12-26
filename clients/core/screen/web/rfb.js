// SPDX-License-Identifier: Apache-2.0

// RFB 3.8 client: protocol, decoders and drawing.
//
// The gateway has already logged in to the device, so the security
// phase here always ends in "no authentication".

import { Inflate } from './inflate.js';

const ENC_RAW = 0;
const ENC_COPYRECT = 1;
const ENC_RRE = 2;
const ENC_HEXTILE = 5;
const ENC_TIGHT = 7;
const ENC_ZRLE = 16;
const ENC_CURSOR = -239;
const ENC_CURSOR_ALPHA = -314;
const ENC_DESKTOP_SIZE = -223;
const ENC_LAST_RECT = -224;
const ENC_POINTER_POS = -232;
const ENC_QUALITY_0 = -32;
const ENC_EXT_CLIPBOARD = -1063131698;

const CLIP_TEXT = 1;
const CLIP_CAPS = 1 << 24;
const CLIP_REQUEST = 1 << 25;
const CLIP_PEEK = 1 << 26;
const CLIP_NOTIFY = 1 << 27;
const CLIP_PROVIDE = 1 << 28;

// How many update requests may be outstanding. Two keeps a frame in
// flight while the previous one is drawn, so the frame rate is not
// tied to the round-trip time, and still bounds how far the device
// can run ahead of what the viewer has shown.
const PIPELINE = 2;

// Byte queue over the WebSocket messages.
class Reader {
  constructor() {
    this.chunks = [];
    this.head = 0;
    this.avail = 0;
    this.waiting = null;
    this.error = null;
  }

  push(chunk) {
    this.chunks.push(chunk);
    this.avail += chunk.length;
    this.wake();
  }

  fail(err) {
    this.error = err;
    this.wake();
  }

  wake() {
    const w = this.waiting;
    if (w && (this.error || this.avail >= w.n)) {
      this.waiting = null;
      w.resolve();
    }
  }

  // need resolves once n bytes are buffered. It returns undefined,
  // not a promise, when they already are, so the hot path does not
  // yield.
  need(n) {
    if (this.error) throw this.error;
    if (this.avail >= n) return undefined;
    return new Promise((resolve) => {
      this.waiting = { n, resolve };
    }).then(() => {
      if (this.error) throw this.error;
    });
  }

  // take returns the next n bytes. The view is only valid until the
  // caller yields.
  take(n) {
    const first = this.chunks[0];
    if (first.length - this.head >= n) {
      const out = first.subarray(this.head, this.head + n);
      this.head += n;
      this.avail -= n;
      if (this.head === first.length) {
        this.chunks.shift();
        this.head = 0;
      }
      return out;
    }
    const out = new Uint8Array(n);
    let off = 0;
    while (off < n) {
      const c = this.chunks[0];
      const k = Math.min(n - off, c.length - this.head);
      out.set(c.subarray(this.head, this.head + k), off);
      off += k;
      this.head += k;
      if (this.head === c.length) {
        this.chunks.shift();
        this.head = 0;
      }
    }
    this.avail -= n;
    return out;
  }
}

function u16(b, o) {
  return (b[o] << 8) | b[o + 1];
}

function u32(b, o) {
  return ((b[o] << 24) | (b[o + 1] << 16) | (b[o + 2] << 8) | b[o + 3]) >>> 0;
}

function s32(b, o) {
  return (b[o] << 24) | (b[o + 1] << 16) | (b[o + 2] << 8) | b[o + 3];
}

function putU32(b, o, v) {
  b[o] = v >>> 24;
  b[o + 1] = v >>> 16;
  b[o + 2] = v >>> 8;
  b[o + 3] = v;
}

// rgb3ToRgba expands n three-byte pixels into an RGBA buffer.
function rgb3ToRgba(src, so, dst, n) {
  for (let i = 0, d = 0; i < n; i++, d += 4, so += 3) {
    dst[d] = src[so];
    dst[d + 1] = src[so + 1];
    dst[d + 2] = src[so + 2];
    dst[d + 3] = 255;
  }
}

export class RFB extends EventTarget {
  // send is a function that writes one Uint8Array to the transport.
  constructor(canvas, send) {
    super();
    this.canvas = canvas;
    this.ctx = canvas.getContext('2d', { alpha: false, desynchronized: true });
    this.send = send;
    this.reader = new Reader();
    this.width = 0;
    this.height = 0;
    this.name = '';
    this.quality = 6;
    this.viewOnly = false;
    this.outstanding = 0;
    this.closed = false;
    this.zrle = new Inflate();
    this.tight = [new Inflate(), new Inflate(), new Inflate(), new Inflate()];
    this.extClipboard = false;
    this.pendingClipboard = null;
    this.stats = { frames: 0, bytes: 0, rects: 0, lastFrameMs: 0 };
    this.frameStart = 0;
    this.run().catch((err) => {
      if (!this.closed) this.dispatchEvent(new CustomEvent('error', { detail: err }));
    });
  }

  // Transport hooks.
  feed(chunk) {
    this.stats.bytes += chunk.length;
    this.reader.push(chunk);
  }

  close(err) {
    this.closed = true;
    this.reader.fail(err || new Error('closed'));
  }

  async read(n) {
    const w = this.reader.need(n);
    if (w) await w;
    return this.reader.take(n);
  }

  async run() {
    // Version.
    let b = await this.read(12);
    const banner = String.fromCharCode(...b);
    if (!banner.startsWith('RFB ')) throw new Error('not an RFB server');
    this.send(new TextEncoder().encode('RFB 003.008\n'));
    // Security: the gateway offers "none" only.
    b = await this.read(1);
    const count = b[0];
    if (count === 0) throw new Error(await this.reason());
    b = await this.read(count);
    if (!b.includes(1)) throw new Error('the device asks for a login the viewer cannot do itself');
    this.send(new Uint8Array([1]));
    b = await this.read(4);
    if (u32(b, 0) !== 0) throw new Error(await this.reason());
    // Init.
    this.send(new Uint8Array([1]));
    b = await this.read(24);
    const w = u16(b, 0);
    const h = u16(b, 2);
    const nameLen = u32(b, 20);
    this.name = new TextDecoder().decode((await this.read(nameLen)).slice());
    this.resize(w, h);
    this.sendPixelFormat();
    this.sendEncodings();
    this.dispatchEvent(new CustomEvent('ready'));
    this.requestUpdates(false);

    for (;;) {
      b = await this.read(1);
      switch (b[0]) {
        case 0:
          await this.framebufferUpdate();
          break;
        case 1: {
          b = (await this.read(5)).slice();
          await this.read(u16(b, 3) * 6);
          break;
        }
        case 2:
          this.dispatchEvent(new CustomEvent('bell'));
          break;
        case 3:
          await this.serverCutText();
          break;
        default:
          throw new Error(`unknown message type ${b[0]} from the device`);
      }
    }
  }

  async reason() {
    const b = await this.read(4);
    const text = await this.read(Math.min(u32(b, 0), 1024));
    return new TextDecoder().decode(text.slice()) || 'connection refused';
  }

  resize(w, h) {
    this.width = w;
    this.height = h;
    this.canvas.width = w;
    this.canvas.height = h;
    this.ctx.fillStyle = '#000';
    this.ctx.fillRect(0, 0, w, h);
    this.dispatchEvent(new CustomEvent('resize', { detail: { width: w, height: h } }));
  }

  sendPixelFormat() {
    // 32 bits, little-endian, red in the low byte: the bytes of a
    // pixel are R, G, B, x, which is what a canvas wants.
    const m = new Uint8Array(20);
    m[0] = 0;
    m[4] = 32;
    m[5] = 24;
    m[6] = 0;
    m[7] = 1;
    m[8] = 0;
    m[9] = 255;
    m[10] = 0;
    m[11] = 255;
    m[12] = 0;
    m[13] = 255;
    m[14] = 0;
    m[15] = 8;
    m[16] = 16;
    this.send(m);
  }

  sendEncodings() {
    const encs = [ENC_TIGHT, ENC_ZRLE, ENC_HEXTILE, ENC_COPYRECT, ENC_RRE, ENC_RAW];
    encs.push(ENC_CURSOR_ALPHA, ENC_CURSOR, ENC_DESKTOP_SIZE, ENC_LAST_RECT, ENC_POINTER_POS, ENC_EXT_CLIPBOARD);
    if (this.quality >= 0) encs.push(ENC_QUALITY_0 + this.quality);
    const m = new Uint8Array(4 + encs.length * 4);
    m[0] = 2;
    m[2] = encs.length >> 8;
    m[3] = encs.length;
    encs.forEach((e, i) => putU32(m, 4 + i * 4, e >>> 0));
    this.send(m);
  }

  // setQuality takes a Tight JPEG level 0-9, or -1 for lossless.
  setQuality(q) {
    if (q === this.quality) return;
    this.quality = q;
    if (this.width) this.sendEncodings();
  }

  requestUpdates(incremental) {
    while (this.outstanding < PIPELINE) {
      const m = new Uint8Array(10);
      m[0] = 3;
      m[1] = incremental ? 1 : 0;
      m[6] = this.width >> 8;
      m[7] = this.width;
      m[8] = this.height >> 8;
      m[9] = this.height;
      this.send(m);
      this.outstanding++;
      incremental = true;
    }
  }

  refresh() {
    this.outstanding = Math.max(0, this.outstanding - 1);
    this.requestUpdates(false);
  }

  async framebufferUpdate() {
    const started = performance.now();
    let b = await this.read(3);
    const count = u16(b, 1);
    // Rectangles are decoded as they arrive, and drawn together once
    // the whole update is in, so a frame never shows half-applied.
    const ops = [];
    let resized = false;
    for (let i = 0; i < count; i++) {
      b = await this.read(12);
      const x = u16(b, 0);
      const y = u16(b, 2);
      const w = u16(b, 4);
      const h = u16(b, 6);
      const enc = s32(b, 8);
      if (enc === ENC_LAST_RECT) break;
      if (enc === ENC_DESKTOP_SIZE) {
        ops.push({ resize: [w, h] });
        resized = true;
        continue;
      }
      if (enc === ENC_POINTER_POS) {
        this.dispatchEvent(new CustomEvent('hostpointer', { detail: { x, y } }));
        continue;
      }
      if (enc === ENC_CURSOR || enc === ENC_CURSOR_ALPHA) {
        await this.cursor(x, y, w, h, enc === ENC_CURSOR_ALPHA);
        continue;
      }
      this.stats.rects++;
      switch (enc) {
        case ENC_RAW:
          await this.raw(ops, x, y, w, h);
          break;
        case ENC_COPYRECT:
          b = await this.read(4);
          ops.push({ copy: [u16(b, 0), u16(b, 2), x, y, w, h] });
          break;
        case ENC_RRE:
          await this.rre(ops, x, y, w, h);
          break;
        case ENC_HEXTILE:
          await this.hextile(ops, x, y, w, h);
          break;
        case ENC_ZRLE:
          await this.zrleRect(ops, x, y, w, h);
          break;
        case ENC_TIGHT:
          await this.tightRect(ops, x, y, w, h);
          break;
        default:
          throw new Error(`the device used encoding ${enc}, which was not offered`);
      }
    }
    // Ask for the next frame now; it travels while this one is drawn.
    this.outstanding = Math.max(0, this.outstanding - 1);
    if (!resized) this.requestUpdates(true);
    await this.draw(ops);
    if (resized) this.requestUpdates(false);
    this.stats.frames++;
    this.stats.lastFrameMs = performance.now() - started;
    this.dispatchEvent(new CustomEvent('frame'));
  }

  async draw(ops) {
    for (const op of ops) if (op.bitmap) op.image = await op.bitmap;
    const ctx = this.ctx;
    for (const op of ops) {
      if (op.resize) this.resize(op.resize[0], op.resize[1]);
      else if (op.fill) {
        ctx.fillStyle = op.fill;
        ctx.fillRect(op.x, op.y, op.w, op.h);
      } else if (op.data) ctx.putImageData(op.data, op.x, op.y);
      else if (op.image) {
        ctx.drawImage(op.image, op.x, op.y);
        op.image.close();
      } else if (op.copy) {
        const [sx, sy, dx, dy, w, h] = op.copy;
        ctx.drawImage(this.canvas, sx, sy, w, h, dx, dy, w, h);
      }
    }
  }

  async raw(ops, x, y, w, h) {
    const src = await this.read(w * h * 4);
    const img = new ImageData(w, h);
    img.data.set(src);
    const d = img.data;
    for (let i = 3; i < d.length; i += 4) d[i] = 255;
    ops.push({ data: img, x, y });
  }

  async rre(ops, x, y, w, h) {
    let b = await this.read(8);
    const n = u32(b, 0);
    ops.push({ fill: `rgb(${b[4]},${b[5]},${b[6]})`, x, y, w, h });
    for (let i = 0; i < n; i++) {
      b = await this.read(12);
      ops.push({ fill: `rgb(${b[0]},${b[1]},${b[2]})`, x: x + u16(b, 4), y: y + u16(b, 6), w: u16(b, 8), h: u16(b, 10) });
    }
  }

  async hextile(ops, x, y, w, h) {
    const img = new ImageData(w, h);
    const px = new Uint32Array(img.data.buffer);
    let bg = 0xff000000;
    let fg = 0xff000000;
    const rgba = (b, o) => (0xff000000 | (b[o + 2] << 16) | (b[o + 1] << 8) | b[o]) >>> 0;
    const fillRect = (rx, ry, rw, rh, c) => {
      for (let j = ry; j < ry + rh; j++) px.fill(c, j * w + rx, j * w + rx + rw);
    };
    for (let ty = 0; ty < h; ty += 16) {
      for (let tx = 0; tx < w; tx += 16) {
        const tw = Math.min(16, w - tx);
        const th = Math.min(16, h - ty);
        const sub = (await this.read(1))[0];
        if (sub & 1) {
          const b = await this.read(tw * th * 4);
          for (let j = 0; j < th; j++) for (let i = 0; i < tw; i++) px[(ty + j) * w + tx + i] = rgba(b, (j * tw + i) * 4);
          continue;
        }
        if (sub & 2) bg = rgba(await this.read(4), 0);
        if (sub & 4) fg = rgba(await this.read(4), 0);
        fillRect(tx, ty, tw, th, bg);
        if (!(sub & 8)) continue;
        const n = (await this.read(1))[0];
        for (let k = 0; k < n; k++) {
          let c = fg;
          if (sub & 16) c = rgba(await this.read(4), 0);
          const b = await this.read(2);
          fillRect(tx + (b[0] >> 4), ty + (b[0] & 15), (b[1] >> 4) + 1, (b[1] & 15) + 1, c);
        }
      }
    }
    ops.push({ data: img, x, y });
  }

  async zrleRect(ops, x, y, w, h) {
    let b = await this.read(4);
    const z = this.zrle.push(await this.read(u32(b, 0)), w * h * 3 + 64);
    const img = new ImageData(w, h);
    const d = img.data;
    let p = 0;
    const run = () => {
      let n = 1;
      let v;
      do {
        v = z[p++];
        n += v;
      } while (v === 255);
      return n;
    };
    const pal = new Uint8Array(127 * 3);
    for (let ty = 0; ty < h; ty += 64) {
      for (let tx = 0; tx < w; tx += 64) {
        const tw = Math.min(64, w - tx);
        const th = Math.min(64, h - ty);
        const sub = z[p++];
        const set = (i, r, g, bl) => {
          const o = ((ty + ((i / tw) | 0)) * w + tx + (i % tw)) * 4;
          d[o] = r;
          d[o + 1] = g;
          d[o + 2] = bl;
          d[o + 3] = 255;
        };
        if (sub === 0) {
          for (let j = 0; j < th; j++) {
            rgb3ToRgba(z, p, d.subarray(((ty + j) * w + tx) * 4), tw);
            p += tw * 3;
          }
        } else if (sub === 1) {
          for (let i = 0; i < tw * th; i++) set(i, z[p], z[p + 1], z[p + 2]);
          p += 3;
        } else if (sub <= 16) {
          pal.set(z.subarray(p, p + sub * 3));
          p += sub * 3;
          const bits = sub === 2 ? 1 : sub <= 4 ? 2 : 4;
          for (let j = 0; j < th; j++) {
            let acc = 0;
            let have = 0;
            for (let i = 0; i < tw; i++) {
              if (have === 0) {
                acc = z[p++];
                have = 8;
              }
              have -= bits;
              const k = ((acc >> have) & ((1 << bits) - 1)) * 3;
              set(j * tw + i, pal[k], pal[k + 1], pal[k + 2]);
            }
          }
        } else if (sub === 128) {
          for (let i = 0; i < tw * th; ) {
            const r = z[p];
            const g = z[p + 1];
            const bl = z[p + 2];
            p += 3;
            for (let n = run(); n > 0 && i < tw * th; n--, i++) set(i, r, g, bl);
          }
        } else if (sub >= 130) {
          const size = sub - 128;
          pal.set(z.subarray(p, p + size * 3));
          p += size * 3;
          for (let i = 0; i < tw * th; ) {
            const v = z[p++];
            const k = (v & 127) * 3;
            let n = 1;
            if (v & 128) n = run();
            for (; n > 0 && i < tw * th; n--, i++) set(i, pal[k], pal[k + 1], pal[k + 2]);
          }
        } else {
          throw new Error(`undefined ZRLE tile type ${sub}`);
        }
      }
    }
    if (p > z.length) throw new Error('ZRLE data ended early');
    ops.push({ data: img, x, y });
  }

  async compactLength() {
    let b = (await this.read(1))[0];
    let n = b & 0x7f;
    if (b & 0x80) {
      b = (await this.read(1))[0];
      n |= (b & 0x7f) << 7;
      if (b & 0x80) n |= (await this.read(1))[0] << 14;
    }
    return n;
  }

  async tightRect(ops, x, y, w, h) {
    const ctl = (await this.read(1))[0];
    for (let i = 0; i < 4; i++) if ((ctl >> i) & 1) this.tight[i] = new Inflate();
    const kind = ctl >> 4;
    if (kind === 8) {
      const b = await this.read(3);
      ops.push({ fill: `rgb(${b[0]},${b[1]},${b[2]})`, x, y, w, h });
      return;
    }
    if (kind === 9) {
      const n = await this.compactLength();
      // slice: the bytes must outlive this turn of the event loop.
      const blob = new Blob([(await this.read(n)).slice()], { type: 'image/jpeg' });
      ops.push({ bitmap: createImageBitmap(blob), x, y });
      return;
    }
    if (kind > 9) throw new Error(`undefined Tight rectangle type ${kind}`);

    const stream = kind & 3;
    let filter = 0;
    if (kind & 4) filter = (await this.read(1))[0];
    let pal = null;
    let rowBytes = w * 3;
    if (filter === 1) {
      const n = (await this.read(1))[0] + 1;
      pal = (await this.read(n * 3)).slice();
      rowBytes = n === 2 ? (w + 7) >> 3 : w;
    } else if (filter > 2) {
      throw new Error(`undefined Tight filter ${filter}`);
    }
    const size = rowBytes * h;
    let data;
    if (size < 12) data = await this.read(size);
    else data = this.tight[stream].push(await this.read(await this.compactLength()), size);
    if (data.length < size) throw new Error('Tight data ended early');

    const img = new ImageData(w, h);
    const d = img.data;
    if (filter === 2) {
      // Gradient: each sample is the difference from
      // left + above - above-left, clamped to a byte.
      let prev = new Uint8Array(w * 3);
      let cur = new Uint8Array(w * 3);
      for (let j = 0; j < h; j++) {
        for (let i = 0; i < w * 3; i++) {
          let pred = prev[i];
          if (i >= 3) pred += cur[i - 3] - prev[i - 3];
          pred = pred < 0 ? 0 : pred > 255 ? 255 : pred;
          cur[i] = (pred + data[j * w * 3 + i]) & 255;
        }
        rgb3ToRgba(cur, 0, d.subarray(j * w * 4), w);
        [prev, cur] = [cur, prev];
      }
    } else if (pal && pal.length === 6) {
      for (let j = 0; j < h; j++) {
        for (let i = 0; i < w; i++) {
          const k = ((data[j * rowBytes + (i >> 3)] >> (7 - (i & 7))) & 1) * 3;
          const o = (j * w + i) * 4;
          d[o] = pal[k];
          d[o + 1] = pal[k + 1];
          d[o + 2] = pal[k + 2];
          d[o + 3] = 255;
        }
      }
    } else if (pal) {
      for (let i = 0, o = 0; i < w * h; i++, o += 4) {
        const k = data[i] * 3;
        d[o] = pal[k];
        d[o + 1] = pal[k + 1];
        d[o + 2] = pal[k + 2];
        d[o + 3] = 255;
      }
    } else {
      rgb3ToRgba(data, 0, d, w * h);
    }
    ops.push({ data: img, x, y });
  }

  async cursor(hotX, hotY, w, h, alpha) {
    if (w === 0 || h === 0) {
      this.dispatchEvent(new CustomEvent('cursor', { detail: null }));
      if (alpha) await this.read(4);
      return;
    }
    const img = new ImageData(w, h);
    const d = img.data;
    if (alpha) {
      await this.read(4);
      const b = await this.read(w * h * 4);
      for (let i = 0; i < b.length; i += 4) {
        // Premultiplied on the wire; a canvas wants straight alpha.
        const a = b[i + 3];
        const k = a > 0 && a < 255 ? 255 / a : 1;
        d[i] = Math.min(255, b[i] * k);
        d[i + 1] = Math.min(255, b[i + 1] * k);
        d[i + 2] = Math.min(255, b[i + 2] * k);
        d[i + 3] = a;
      }
    } else {
      const b = (await this.read(w * h * 4)).slice();
      const rowBytes = (w + 7) >> 3;
      const mask = await this.read(rowBytes * h);
      for (let j = 0; j < h; j++) {
        for (let i = 0; i < w; i++) {
          const o = (j * w + i) * 4;
          d[o] = b[o];
          d[o + 1] = b[o + 1];
          d[o + 2] = b[o + 2];
          d[o + 3] = (mask[j * rowBytes + (i >> 3)] >> (7 - (i & 7))) & 1 ? 255 : 0;
        }
      }
    }
    this.dispatchEvent(new CustomEvent('cursor', { detail: { image: img, hotX, hotY } }));
  }

  async serverCutText() {
    let b = await this.read(7);
    const len = s32(b, 3);
    if (len >= 0) {
      b = await this.read(len);
      let text = '';
      for (let i = 0; i < b.length; i++) text += String.fromCharCode(b[i]);
      this.dispatchEvent(new CustomEvent('clipboard', { detail: text }));
      return;
    }
    b = (await this.read(-len)).slice();
    const flags = u32(b, 0);
    if (flags & CLIP_CAPS) {
      this.extClipboard = true;
      // Text only; nothing unsolicited.
      this.sendExtClipboard(CLIP_CAPS | CLIP_TEXT | CLIP_REQUEST | CLIP_NOTIFY | CLIP_PROVIDE | CLIP_PEEK, new Uint8Array(4));
      if (this.pendingClipboard !== null) this.sendExtClipboard(CLIP_NOTIFY | CLIP_TEXT);
    } else if (flags & CLIP_REQUEST) {
      if (flags & CLIP_TEXT && this.pendingClipboard !== null) this.provideClipboard();
    } else if (flags & CLIP_PEEK) {
      this.sendExtClipboard(CLIP_NOTIFY | (this.pendingClipboard !== null ? CLIP_TEXT : 0));
    } else if (flags & CLIP_NOTIFY) {
      if (flags & CLIP_TEXT) this.sendExtClipboard(CLIP_REQUEST | CLIP_TEXT);
    } else if (flags & CLIP_PROVIDE) {
      if (!(flags & CLIP_TEXT)) return;
      const z = new Inflate().push(b.subarray(4));
      const n = u32(z, 0);
      let text = new TextDecoder().decode(z.subarray(4, 4 + n));
      text = text.replace(/\0+$/, '').replace(/\r\n/g, '\n');
      this.dispatchEvent(new CustomEvent('clipboard', { detail: text }));
    }
  }

  sendExtClipboard(flags, payload = new Uint8Array(0)) {
    const m = new Uint8Array(12 + payload.length);
    m[0] = 6;
    putU32(m, 4, -(4 + payload.length) >>> 0);
    putU32(m, 8, flags >>> 0);
    m.set(payload, 12);
    this.send(m);
  }

  provideClipboard() {
    const text = new TextEncoder().encode(this.pendingClipboard.replace(/\r?\n/g, '\r\n'));
    const body = new Uint8Array(4 + text.length + 1);
    putU32(body, 0, text.length + 1);
    body.set(text, 4);
    this.sendExtClipboard(CLIP_PROVIDE | CLIP_TEXT, storedZlib(body));
  }

  // setClipboard offers text to the device.
  setClipboard(text) {
    if (this.viewOnly || text === this.pendingClipboard) return;
    this.pendingClipboard = text;
    if (this.extClipboard) {
      this.sendExtClipboard(CLIP_NOTIFY | CLIP_TEXT);
      return;
    }
    // The classic message carries Latin-1 only.
    const m = new Uint8Array(8 + text.length);
    m[0] = 6;
    putU32(m, 4, text.length);
    for (let i = 0; i < text.length; i++) {
      const c = text.charCodeAt(i);
      m[8 + i] = c < 256 ? c : 63;
    }
    this.send(m);
  }

  key(keysym, down) {
    if (this.viewOnly || !this.width) return;
    const m = new Uint8Array(8);
    m[0] = 4;
    m[1] = down ? 1 : 0;
    putU32(m, 4, keysym >>> 0);
    this.send(m);
  }

  pointer(x, y, buttons) {
    if (this.viewOnly || !this.width) return;
    x = Math.max(0, Math.min(this.width - 1, Math.round(x)));
    y = Math.max(0, Math.min(this.height - 1, Math.round(y)));
    this.send(new Uint8Array([5, buttons, x >> 8, x, y >> 8, y]));
  }
}

// storedZlib wraps bytes in a zlib stream without compressing them.
// Clipboard text is small; a real deflater is not worth its size.
function storedZlib(data) {
  const blocks = Math.max(1, Math.ceil(data.length / 65535));
  const out = new Uint8Array(2 + data.length + blocks * 5 + 4);
  out[0] = 0x78;
  out[1] = 0x01;
  let o = 2;
  for (let i = 0, off = 0; i < blocks; i++, off += 65535) {
    const n = Math.min(65535, data.length - off);
    out[o++] = i === blocks - 1 ? 1 : 0;
    out[o++] = n & 255;
    out[o++] = n >> 8;
    out[o++] = ~n & 255;
    out[o++] = (~n >> 8) & 255;
    out.set(data.subarray(off, off + n), o);
    o += n;
  }
  let a = 1;
  let b = 0;
  for (let i = 0; i < data.length; i++) {
    a = (a + data[i]) % 65521;
    b = (b + a) % 65521;
  }
  putU32(out, o, ((b << 16) | a) >>> 0);
  return out;
}

export const _test = { storedZlib, Reader };
