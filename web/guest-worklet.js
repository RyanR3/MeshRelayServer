// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems
//
// Audio worklets of the guest page (guest.js): the console's player (one
// jitter-buffered queue per talker, mixed) and microphone capture. A file of
// its own, not a Blob, so the page's script-src stays 'self'.

class Player extends AudioWorkletProcessor {
    constructor(opts) {
        super();
        this.q = new Map();
        this.pre = opts.processorOptions.prebuffer;
        this.max = opts.processorOptions.maxQueue;
        this.port.onmessage = (e) => {
            const { id, samples } = e.data;
            let t = this.q.get(id);
            if (!t) { t = { bufs: [], off: 0, started: false, queued: 0 }; this.q.set(id, t); }
            t.bufs.push(samples); t.queued += samples.length;
            while (t.queued > this.max && t.bufs.length > 1) { t.queued -= t.bufs[0].length - t.off; t.bufs.shift(); t.off = 0; }
            if (t.queued >= this.pre) t.started = true;
        };
    }
    process(inputs, outputs) {
        const out = outputs[0][0];
        out.fill(0);
        for (const [, t] of this.q) {
            if (!t.started) continue;
            let i = 0;
            while (i < out.length && t.bufs.length) {
                const b = t.bufs[0];
                const n = Math.min(out.length - i, b.length - t.off);
                for (let k = 0; k < n; k++) out[i + k] += b[t.off + k];
                i += n; t.off += n; t.queued -= n;
                if (t.off >= b.length) { t.bufs.shift(); t.off = 0; }
            }
            if (!t.bufs.length) { t.started = false; t.queued = 0; }
        }
        for (let k = 0; k < out.length; k++) out[k] = Math.max(-1, Math.min(1, out[k]));
        return true;
    }
}
registerProcessor('mr-guest-player', Player);

class Capture extends AudioWorkletProcessor {
    process(inputs) {
        const ch = inputs[0] && inputs[0][0];
        if (ch && ch.length) this.port.postMessage(ch.slice(0));
        return true;
    }
}
registerProcessor('mr-guest-capture', Capture);
