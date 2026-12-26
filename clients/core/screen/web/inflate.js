// SPDX-License-Identifier: Apache-2.0

// A streaming zlib decoder for RFB.
//
// RFB keeps one deflate stream open for the life of a connection and
// sends it in pieces, each ending on a sync flush. push() takes one
// piece and returns everything it decodes to. The last 32 KiB of
// output stay behind as the dictionary for the next piece.

const WINDOW = 32768;
const FAST_BITS = 9;

const LEN_BASE = new Uint16Array([
  3, 4, 5, 6, 7, 8, 9, 10, 11, 13, 15, 17, 19, 23, 27, 31, 35, 43, 51, 59, 67, 83, 99, 115, 131,
  163, 195, 227, 258,
]);
const LEN_EXTRA = new Uint8Array([
  0, 0, 0, 0, 0, 0, 0, 0, 1, 1, 1, 1, 2, 2, 2, 2, 3, 3, 3, 3, 4, 4, 4, 4, 5, 5, 5, 5, 0,
]);
const DIST_BASE = new Uint16Array([
  1, 2, 3, 4, 5, 7, 9, 13, 17, 25, 33, 49, 65, 97, 129, 193, 257, 385, 513, 769, 1025, 1537, 2049,
  3073, 4097, 6145, 8193, 12289, 16385, 24577,
]);
const DIST_EXTRA = new Uint8Array([
  0, 0, 0, 0, 1, 1, 2, 2, 3, 3, 4, 4, 5, 5, 6, 6, 7, 7, 8, 8, 9, 9, 10, 10, 11, 11, 12, 12, 13, 13,
]);
const CL_ORDER = new Uint8Array([16, 17, 18, 0, 8, 7, 9, 6, 10, 5, 11, 4, 12, 3, 13, 2, 14, 1, 15]);

// A Huffman table: codes of up to FAST_BITS resolve with one lookup,
// longer ones fall back to the canonical walk.
function buildTable(lengths, n) {
  const count = new Uint16Array(16);
  for (let i = 0; i < n; i++) count[lengths[i]]++;
  count[0] = 0;
  const offs = new Uint16Array(16);
  for (let i = 1; i < 16; i++) offs[i] = offs[i - 1] + count[i - 1];
  const symbol = new Uint16Array(n);
  for (let i = 0; i < n; i++) if (lengths[i]) symbol[offs[lengths[i]]++] = i;

  const fast = new Uint16Array(1 << FAST_BITS);
  let code = 0;
  let index = 0;
  for (let len = 1; len <= FAST_BITS; len++) {
    for (let k = 0; k < count[len]; k++, code++, index++) {
      let rev = 0;
      for (let b = 0; b < len; b++) rev |= ((code >> b) & 1) << (len - 1 - b);
      const entry = (symbol[index] << 4) | len;
      for (let i = rev; i < 1 << FAST_BITS; i += 1 << len) fast[i] = entry;
    }
    code <<= 1;
  }
  return { count, symbol, fast };
}

let fixedLit = null;
let fixedDist = null;

function fixedTables() {
  if (!fixedLit) {
    const l = new Uint8Array(288);
    l.fill(8, 0, 144);
    l.fill(9, 144, 256);
    l.fill(7, 256, 280);
    l.fill(8, 280, 288);
    fixedLit = buildTable(l, 288);
    fixedDist = buildTable(new Uint8Array(30).fill(5), 30);
  }
}

export class Inflate {
  constructor() {
    this.started = false;
    this.history = new Uint8Array(0);
    // Bit reader state, valid during one push.
    this.src = null;
    this.pos = 0;
    this.bitbuf = 0;
    this.bitcnt = 0;
    this.out = null;
    this.op = 0;
  }

  // push decodes one piece of the stream. sizeHint is the expected
  // output size, when the caller knows it.
  push(chunk, sizeHint = 0) {
    this.src = chunk;
    this.pos = 0;
    this.bitbuf = 0;
    this.bitcnt = 0;
    if (!this.started) {
      if (chunk.length < 2 || (chunk[0] & 0x0f) !== 8 || ((chunk[0] << 8) | chunk[1]) % 31 !== 0) {
        throw new Error('inflate: not a zlib stream');
      }
      if (chunk[1] & 0x20) throw new Error('inflate: preset dictionary is not supported');
      this.pos = 2;
      this.started = true;
    }
    const hist = this.history.length;
    this.out = new Uint8Array(hist + Math.max(sizeHint, chunk.length * 4, 1024));
    this.out.set(this.history);
    this.op = hist;

    while (this.pos < this.src.length || this.bitcnt >= 3) {
      const final = this.bits(1);
      const type = this.bits(2);
      if (type === 0) this.stored();
      else if (type === 1) {
        fixedTables();
        this.block(fixedLit, fixedDist);
      } else if (type === 2) this.dynamic();
      else throw new Error('inflate: bad block type');
      if (final) break;
    }

    const result = this.out.subarray(hist, this.op);
    const keep = Math.min(WINDOW, this.op);
    // slice copies, so the returned view stays valid on its own buffer
    // while the history is carried in a fresh one.
    this.history = this.out.slice(this.op - keep, this.op);
    this.src = null;
    this.out = null;
    return result;
  }

  fill() {
    while (this.bitcnt <= 24 && this.pos < this.src.length) {
      this.bitbuf |= this.src[this.pos++] << this.bitcnt;
      this.bitcnt += 8;
    }
  }

  bits(n) {
    if (this.bitcnt < n) {
      this.fill();
      if (this.bitcnt < n) throw new Error('inflate: truncated input');
    }
    const v = this.bitbuf & ((1 << n) - 1);
    this.bitbuf >>>= n;
    this.bitcnt -= n;
    return v;
  }

  ensure(n) {
    if (this.op + n <= this.out.length) return;
    const bigger = new Uint8Array(Math.max(this.out.length * 2, this.op + n));
    bigger.set(this.out.subarray(0, this.op));
    this.out = bigger;
  }

  stored() {
    // Drop the bits left in the current byte.
    const drop = this.bitcnt & 7;
    this.bitbuf >>>= drop;
    this.bitcnt -= drop;
    const len = this.bits(16);
    const nlen = this.bits(16);
    if ((len ^ nlen) !== 0xffff) throw new Error('inflate: stored block length mismatch');
    this.ensure(len);
    let n = len;
    while (n > 0 && this.bitcnt >= 8) {
      this.out[this.op++] = this.bitbuf & 0xff;
      this.bitbuf >>>= 8;
      this.bitcnt -= 8;
      n--;
    }
    if (this.pos + n > this.src.length) throw new Error('inflate: truncated input');
    this.out.set(this.src.subarray(this.pos, this.pos + n), this.op);
    this.op += n;
    this.pos += n;
  }

  decode(t) {
    if (this.bitcnt < 15) this.fill();
    const e = t.fast[this.bitbuf & ((1 << FAST_BITS) - 1)];
    if (e) {
      const len = e & 15;
      if (len > this.bitcnt) throw new Error('inflate: truncated input');
      this.bitbuf >>>= len;
      this.bitcnt -= len;
      return e >> 4;
    }
    let code = 0;
    let first = 0;
    let index = 0;
    for (let len = 1; len <= 15; len++) {
      if (this.bitcnt < 1) throw new Error('inflate: truncated input');
      code |= this.bitbuf & 1;
      this.bitbuf >>>= 1;
      this.bitcnt--;
      const c = t.count[len];
      if (code - c < first) return t.symbol[index + (code - first)];
      index += c;
      first += c;
      first <<= 1;
      code <<= 1;
    }
    throw new Error('inflate: bad Huffman code');
  }

  dynamic() {
    const hlit = this.bits(5) + 257;
    const hdist = this.bits(5) + 1;
    const hclen = this.bits(4) + 4;
    if (hlit > 286 || hdist > 30) throw new Error('inflate: bad table sizes');
    const cl = new Uint8Array(19);
    for (let i = 0; i < hclen; i++) cl[CL_ORDER[i]] = this.bits(3);
    const clTable = buildTable(cl, 19);
    const lengths = new Uint8Array(hlit + hdist);
    for (let i = 0; i < hlit + hdist; ) {
      const sym = this.decode(clTable);
      if (sym < 16) {
        lengths[i++] = sym;
        continue;
      }
      let prev = 0;
      let rep;
      if (sym === 16) {
        if (i === 0) throw new Error('inflate: repeat with no previous length');
        prev = lengths[i - 1];
        rep = 3 + this.bits(2);
      } else if (sym === 17) rep = 3 + this.bits(3);
      else rep = 11 + this.bits(7);
      if (i + rep > hlit + hdist) throw new Error('inflate: too many code lengths');
      while (rep--) lengths[i++] = prev;
    }
    if (lengths[256] === 0) throw new Error('inflate: no end-of-block code');
    this.block(buildTable(lengths.subarray(0, hlit), hlit), buildTable(lengths.subarray(hlit), hdist));
  }

  block(lit, dist) {
    for (;;) {
      const sym = this.decode(lit);
      if (sym < 256) {
        if (this.op === this.out.length) this.ensure(1);
        this.out[this.op++] = sym;
        continue;
      }
      if (sym === 256) return;
      const li = sym - 257;
      if (li >= 29) throw new Error('inflate: bad length code');
      const len = LEN_BASE[li] + this.bits(LEN_EXTRA[li]);
      const di = this.decode(dist);
      if (di >= 30) throw new Error('inflate: bad distance code');
      const d = DIST_BASE[di] + this.bits(DIST_EXTRA[di]);
      if (d > this.op) throw new Error('inflate: distance too far back');
      this.ensure(len);
      const out = this.out;
      let from = this.op - d;
      let to = this.op;
      if (d >= len) {
        out.copyWithin(to, from, from + len);
      } else {
        // The copy overlaps its own output: repeat byte by byte.
        for (let i = 0; i < len; i++) out[to++] = out[from++];
      }
      this.op += len;
    }
  }
}
