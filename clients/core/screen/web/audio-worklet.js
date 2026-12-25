// SPDX-License-Identifier: Apache-2.0

// Playback of the device's sound. This file is loaded twice: as an
// AudioWorklet module, where it registers the processor, and as a
// plain module by audio.js, which uses JitterBuffer directly on
// pages where worklets are not available (pages that are not a
// secure context, such as http://<mesh-ip>:54111).

const HEADER = 8; // bytes before the PCM in a frame; see audio.go

// JitterBuffer holds a short queue of stereo samples between the
// network, which delivers 20 ms frames unevenly, and the sound card,
// which asks for samples evenly. Playback starts when `target`
// samples wait, so small delays do not cause gaps, and the queue is
// cut back to `target` when it passes `limit`, so delay never
// builds up.
export class JitterBuffer {
  constructor(rate) {
    this.cap = rate; // one second
    this.left = new Float32Array(this.cap);
    this.right = new Float32Array(this.cap);
    this.head = 0; // next sample to play
    this.size = 0;
    this.target = Math.round(rate * 0.08);
    this.limit = Math.round(rate * 0.25);
    this.playing = false;
    this.draining = false;
    this.underruns = 0;
    this.dropped = 0; // samples cut to keep the delay bounded
    this.energy = 0; // sum of squares played since takeStats
    this.played = 0;
  }

  // push adds one frame: an ArrayBuffer holding the header and
  // interleaved 16-bit samples. The samples are little endian, as
  // is every platform browsers run on.
  push(frame) {
    const pcm = new Int16Array(frame, HEADER);
    const n = pcm.length >> 1;
    let w = (this.head + this.size) % this.cap;
    for (let i = 0; i < n; i++) {
      this.left[w] = pcm[2 * i] / 32768;
      this.right[w] = pcm[2 * i + 1] / 32768;
      if (++w === this.cap) w = 0;
    }
    this.size += n;
    this.draining = false;
    if (this.size > this.limit) {
      const cut = this.size - this.target;
      this.head = (this.head + cut) % this.cap;
      this.size -= cut;
      this.dropped += cut;
    }
    if (!this.playing && this.size >= this.target) this.playing = true;
  }

  // drain plays out what is queued without waiting for more: the
  // device said that silence follows.
  drain() {
    this.draining = true;
    if (this.size > 0) this.playing = true;
  }

  // pull fills one output block, with silence where nothing waits.
  pull(outL, outR) {
    const n = outL.length;
    let k = 0;
    if (this.playing) {
      k = Math.min(n, this.size);
      let r = this.head;
      for (let i = 0; i < k; i++) {
        const a = this.left[r];
        const b = this.right[r];
        outL[i] = a;
        outR[i] = b;
        this.energy += a * a + b * b;
        if (++r === this.cap) r = 0;
      }
      this.head = r;
      this.size -= k;
      this.played += k;
      if (k < n) {
        // Ran dry: wait for `target` again before playing on.
        this.playing = false;
        if (!this.draining) this.underruns++;
      }
    }
    for (let i = k; i < n; i++) outL[i] = outR[i] = 0;
  }

  // takeStats reports and resets the counters of what was played.
  takeStats(rate) {
    const s = {
      bufferedMs: Math.round((this.size / rate) * 1000),
      underruns: this.underruns,
      droppedMs: Math.round((this.dropped / rate) * 1000),
      played: this.played,
      outRms: this.played ? Math.sqrt(this.energy / (2 * this.played)) : 0,
    };
    this.energy = 0;
    this.played = 0;
    return s;
  }
}

if (typeof AudioWorkletProcessor !== 'undefined' && typeof registerProcessor === 'function') {
  class PCMPlayer extends AudioWorkletProcessor {
    constructor() {
      super();
      this.buffer = new JitterBuffer(sampleRate);
      this.blocks = 0;
      this.port.onmessage = (e) => {
        if (e.data === 'silence') this.buffer.drain();
        else this.buffer.push(e.data);
      };
    }

    process(_inputs, outputs) {
      const out = outputs[0];
      this.buffer.pull(out[0], out[1] || out[0]);
      // About five reports a second.
      if (++this.blocks * out[0].length >= sampleRate / 5) {
        this.blocks = 0;
        this.port.postMessage(this.buffer.takeStats(sampleRate));
      }
      return true;
    }
  }
  registerProcessor('bamboo-pcm', PCMPlayer);
}
