// SPDX-License-Identifier: Apache-2.0

// The sound of a device: a WebSocket that delivers 20 ms frames of
// 48 kHz stereo PCM (the format is described in audio.go) and a
// player that queues and plays them. Nothing is recorded, and the
// microphone is not used.

import { JitterBuffer } from './audio-worklet.js';

const RATE = 48000;
const HEADER = 8;
const KIND_PCM = 1;

export class AudioPlayer {
  constructor() {
    this.ctx = null;
    this.ws = null;
    this.node = null;
    this.stopped = false;
    this.onend = null; // called when the stream ends by itself
    // Read by the end-to-end tests through window.__screens.
    this.stats = {
      mode: '',
      state: '',
      frames: 0, // PCM frames received
      silences: 0, // silence markers received
      bytes: 0,
      lost: 0, // frames the device did not send to us in time
      rms: 0, // level of the newest frame, 0..1
      lastFrameAt: 0,
      bufferedMs: 0,
      underruns: 0,
      droppedMs: 0,
      played: 0, // samples played in the last report
      outRms: 0, // level of what was played in the last report
    };
  }

  // start must be called from a user gesture where the browser asks
  // for one; without it the context waits and is resumed by the next
  // click or key. It resolves with the device's answer:
  // {ok} or {error, detail}.
  async start(peer, creds) {
    const Ctx = window.AudioContext || window.webkitAudioContext;
    if (!Ctx) return { error: 'unsupported' };
    try {
      // Created at the stream's rate, so the browser does any
      // conversion to the sound card's rate.
      this.ctx = new Ctx({ sampleRate: RATE, latencyHint: 'interactive' });
    } catch {
      return { error: 'unsupported' };
    }
    const ctx = this.ctx;
    if (ctx.sampleRate !== RATE) return this.fail({ error: 'unsupported' });
    ctx.resume().catch(() => {});
    ctx.onstatechange = () => (this.stats.state = ctx.state);
    this.stats.state = ctx.state;
    this.unlock = () => ctx.resume().catch(() => {});
    window.addEventListener('pointerdown', this.unlock, true);
    window.addEventListener('keydown', this.unlock, true);

    let feed;
    let drain;
    try {
      if (ctx.audioWorklet) {
        await ctx.audioWorklet.addModule('audio-worklet.js');
        if (this.stopped) return { error: 'stopped' };
        const node = new AudioWorkletNode(ctx, 'bamboo-pcm', {
          numberOfInputs: 0,
          numberOfOutputs: 1,
          outputChannelCount: [2],
        });
        node.port.onmessage = (e) => Object.assign(this.stats, e.data);
        feed = (frame) => node.port.postMessage(frame, [frame]);
        drain = () => node.port.postMessage('silence');
        this.node = node;
        this.stats.mode = 'worklet';
      } else {
        // Not a secure context: no worklets. The older callback
        // node runs on the page's own thread, which is good enough.
        const buffer = new JitterBuffer(RATE);
        const node = ctx.createScriptProcessor(1024, 0, 2);
        let blocks = 0;
        node.onaudioprocess = (e) => {
          const out = e.outputBuffer;
          buffer.pull(out.getChannelData(0), out.getChannelData(1));
          if (++blocks * 1024 >= RATE / 5) {
            blocks = 0;
            Object.assign(this.stats, buffer.takeStats(RATE));
          }
        };
        feed = (frame) => buffer.push(frame);
        drain = () => buffer.drain();
        this.node = node;
        this.stats.mode = 'script';
      }
      this.node.connect(ctx.destination);
    } catch (err) {
      return this.fail({ error: 'unsupported', detail: String((err && err.message) || err) });
    }

    const url = new URL('audio', location.href);
    url.protocol = url.protocol === 'https:' ? 'wss:' : 'ws:';
    if (peer) url.searchParams.set('peer', peer);
    return new Promise((resolve) => {
      const ws = new WebSocket(url);
      ws.binaryType = 'arraybuffer';
      this.ws = ws;
      let greeted = false;
      let last = -1;
      ws.onopen = () => ws.send(JSON.stringify(creds || { username: '', password: '' }));
      ws.onmessage = (e) => {
        if (!greeted) {
          greeted = true;
          let st = { error: 'unreachable' };
          try {
            st = JSON.parse(e.data);
          } catch {
            // Not a gateway on the other end.
          }
          resolve(st.ok ? st : this.fail(st));
          return;
        }
        if (!(e.data instanceof ArrayBuffer) || e.data.byteLength < HEADER) return;
        const head = new DataView(e.data, 0, HEADER);
        const seq = head.getUint32(4);
        const s = this.stats;
        if (head.getUint8(0) !== KIND_PCM) {
          s.silences++;
          s.rms = 0;
          last = -1;
          drain();
          return;
        }
        if (last >= 0 && seq > last + 1) s.lost += seq - last - 1;
        last = seq;
        s.frames++;
        s.bytes += e.data.byteLength;
        s.lastFrameAt = performance.now();
        s.rms = rms(e.data);
        feed(e.data);
      };
      ws.onclose = () => {
        if (!greeted) resolve(this.fail({ error: 'unreachable' }));
        else if (!this.stopped && this.onend) this.onend();
      };
    });
  }

  fail(st) {
    this.stop();
    return st;
  }

  stop() {
    this.stopped = true;
    if (this.unlock) {
      window.removeEventListener('pointerdown', this.unlock, true);
      window.removeEventListener('keydown', this.unlock, true);
      this.unlock = null;
    }
    if (this.ws) {
      this.ws.onmessage = null;
      this.ws.close();
      this.ws = null;
    }
    if (this.node) {
      this.node.disconnect();
      if (this.node.port) this.node.port.onmessage = null;
      else this.node.onaudioprocess = null;
      this.node = null;
    }
    if (this.ctx) {
      this.ctx.onstatechange = null;
      this.ctx.close().catch(() => {});
      this.ctx = null;
      this.stats.state = 'closed';
    }
  }
}

// rms returns the level of one frame, 0..1.
function rms(frame) {
  const pcm = new Int16Array(frame, HEADER);
  let sum = 0;
  for (let i = 0; i < pcm.length; i++) sum += pcm[i] * pcm[i];
  return pcm.length ? Math.sqrt(sum / pcm.length) / 32768 : 0;
}
