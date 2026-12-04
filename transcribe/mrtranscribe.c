// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

// mrtranscribe — speech-to-text for MeshRelay radio recordings.
//
// The server (transcriber.go) starts one long-running process:
//
//   mrtranscribe --model ggml-base.en.bin [--vad ggml-silero.bin] [--threads N] [--lang en]
//
// and writes one request per line on stdin:
//
//   <path to .mrr recording>\t<initial prompt (vocabulary), may be empty>\n
//
// For each request it prints exactly one JSON line on stdout:
//
//   {"ok":true,"text":"...","no_speech":0.12,"audio_ms":2300,"ms":410}
//   {"ok":false,"error":"..."}
//
// Recordings (.mrr, recorder.go) are a series of frames
// [u32 ms offset][u16 len][Opus packet], big endian. They are decoded with
// libopus at 16 kHz mono (Whisper's rate, whatever rate the talker encoded at)
// with pauses kept (capped), then transcribed with whisper.cpp. The model is
// loaded once. Everything runs locally — no audio leaves the server.
//
// Other modes:
//   --selftest            load the model, transcribe 1 s of silence, print ok
//   --file X.mrr [-p ..]  transcribe one recording and exit (testing)
//   --version
//   --turn-gap MS         a pause between speech this long (default 600 ms)
//                         ends a talker turn; a turn left out of the recording's
//                         Whisper call is run again alone; 0 = one call, no check
//   --verbose             print the turns, Whisper calls and re-runs on stderr

#include <errno.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

#include <opus.h>
#include "whisper.h"

#define MRT_VERSION "1.2"
#define RATE 16000
#define MAX_AUDIO_S 600          // recordings stop at 10 min
#define MAX_GAP_MS 1000          // a longer pause in a transmission is shortened to this

static void quiet_log(enum ggml_log_level level, const char *text, void *ud) {
    (void)ud;
    if (level == GGML_LOG_LEVEL_ERROR) fputs(text, stderr);
}

static long now_ms(void) {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return ts.tv_sec * 1000L + ts.tv_nsec / 1000000L;
}

// --- JSON output ---------------------------------------------------------------

static void json_str(FILE *o, const char *s) {
    fputc('"', o);
    for (const unsigned char *p = (const unsigned char *)s; *p; p++) {
        switch (*p) {
        case '"': fputs("\\\"", o); break;
        case '\\': fputs("\\\\", o); break;
        case '\n': fputs("\\n", o); break;
        case '\r': fputs("\\r", o); break;
        case '\t': fputs("\\t", o); break;
        default:
            if (*p < 0x20) fprintf(o, "\\u%04x", *p);
            else fputc(*p, o);
        }
    }
    fputc('"', o);
}

static void reply_error(const char *msg) {
    fputs("{\"ok\":false,\"error\":", stdout);
    json_str(stdout, msg);
    fputs("}\n", stdout);
    fflush(stdout);
}

// --- .mrr → 16 kHz float PCM -----------------------------------------------------

typedef struct { float *s; int n, cap; } pcm_t;

static int pcm_grow(pcm_t *p, int add) {
    if (p->n + add <= p->cap) return 0;
    int cap = p->cap ? p->cap : RATE * 4;
    while (cap < p->n + add) cap *= 2;
    if (cap > RATE * (MAX_AUDIO_S + 5)) return -1;
    float *ns = realloc(p->s, (size_t)cap * sizeof(float));
    if (!ns) return -1;
    p->s = ns; p->cap = cap;
    return 0;
}

static int pcm_silence(pcm_t *p, int n) {
    if (n <= 0) return 0;
    if (pcm_grow(p, n)) return -1;
    memset(p->s + p->n, 0, (size_t)n * sizeof(float));
    p->n += n;
    return 0;
}

// decode_mrr fills p with the recording's audio. Returns NULL or an error.
static const char *decode_mrr(const char *path, pcm_t *p) {
    FILE *f = fopen(path, "rb");
    if (!f) return strerror(errno);
    int err = 0;
    OpusDecoder *dec = opus_decoder_create(RATE, 1, &err);
    if (!dec || err != OPUS_OK) { fclose(f); return "opus decoder init failed"; }

    static unsigned char pkt[4000];
    static opus_int16 frame[RATE / 50 * 6];   // up to 120 ms
    long played_ms = -1;                       // where the previous frame ended
    const char *res = NULL;
    for (;;) {
        unsigned char hdr[6];
        size_t got = fread(hdr, 1, 6, f);
        if (got == 0) break;
        if (got < 6) break; // truncated tail (recording still being written) — keep what we have
        uint32_t off = (uint32_t)hdr[0] << 24 | (uint32_t)hdr[1] << 16 | (uint32_t)hdr[2] << 8 | hdr[3];
        uint16_t len = (uint16_t)(hdr[4] << 8 | hdr[5]);
        if (len == 0 || len > sizeof(pkt)) { res = "corrupt recording"; break; }
        if (fread(pkt, 1, len, f) != len) break;

        // Keep pauses inside the transmission, shortened, so words stay apart.
        if (played_ms >= 0 && (long)off > played_ms + 40) {
            long gap = (long)off - played_ms;
            if (gap > MAX_GAP_MS) gap = MAX_GAP_MS;
            if (pcm_silence(p, (int)(gap * RATE / 1000))) { res = "recording too long"; break; }
        }
        int n = opus_decode(dec, pkt, len, frame, (int)(sizeof(frame) / sizeof(frame[0])), 0);
        if (n < 0) continue; // a bad packet — skip it
        if (pcm_grow(p, n)) { res = "recording too long"; break; }
        for (int i = 0; i < n; i++) p->s[p->n + i] = frame[i] / 32768.0f;
        p->n += n;
        played_ms = (long)off + (long)n * 1000 / RATE;
    }
    opus_decoder_destroy(dec);
    fclose(f);
    return res;
}

// --- transcription -----------------------------------------------------------------

static struct whisper_context *ctx;
static struct whisper_vad_context *vctx;   // optional speech detector (--vad)
static int g_threads = 2;
static int g_ctx_fit = 1;      // size Whisper's window to the audio
static int g_ctx_min = 768;    // smallest window (positions; 50 per second) — smaller loses accuracy
static int g_turn_gap_ms = 600; // a pause this long between speech ends a talker turn (0 = one call)
static int g_verbose = 0;      // print the turns and Whisper calls on stderr (--verbose)
static int g_test_redo = -1;   // testing (--test-redo N): run turn N again anyway (0: every turn)
static const char *g_lang = "en";

#define VAD_PAD_MS 200         // speech detector padding on each side of speech
#define TURN_MAX_S 28          // keep each Whisper call inside its 30 s window
#define MAX_CALLS 12           // turns are run again on their own only up to this many Whisper calls
#define JOIN_PAUSE (RATE / 4)  // the pause put between pieces of speech sent together
#define MIN_WPS 0.5f           // a turn given fewer words a second of talk by the joined call is run again

typedef struct { char *s; size_t len, cap; } text_t;

// text_put appends n bytes of s.
static int text_put(text_t *t, const char *s, size_t n) {
    if (t->len + n + 2 > t->cap) {
        size_t cap = t->cap ? t->cap : 256;
        while (t->len + n + 2 > cap) cap *= 2;
        char *ns = realloc(t->s, cap);
        if (!ns) return -1;
        t->s = ns; t->cap = cap;
    }
    memcpy(t->s + t->len, s, n);
    t->len += n;
    t->s[t->len] = 0;
    return 0;
}

// text_add appends s (leading spaces dropped), space-separated.
static int text_add(text_t *t, const char *s) {
    while (*s == ' ') s++;
    if (!*s) return 0;
    if (t->len && text_put(t, " ", 1)) return -1;
    return text_put(t, s, strlen(s));
}

// run_whisper transcribes p (padded in place) and appends the text to out
// (with out NULL the result is left in ctx for the caller). no_speech is
// raised to the highest no-speech probability seen, so the server can drop
// transmissions that were only squelch noise. Returns NULL or an error.
static const char *run_whisper(pcm_t *p, const char *prompt, float *no_speech, text_t *out) {
    // Whisper wants at least ~1 s; pad short transmissions (and add a little
    // tail so the last word is not clipped).
    int pad = RATE / 4;
    if (p->n + pad < RATE + RATE / 10) pad = RATE + RATE / 10 - p->n;
    if (pcm_silence(p, pad)) return "out of memory";

    struct whisper_full_params wp = whisper_full_default_params(WHISPER_SAMPLING_GREEDY);
    wp.n_threads = g_threads;
    wp.language = g_lang;
    wp.translate = false;
    wp.no_context = true;          // every transmission stands alone
    wp.no_timestamps = true;
    wp.single_segment = false;
    wp.print_progress = false;
    wp.print_realtime = false;
    wp.print_special = false;
    wp.print_timestamps = false;
    wp.suppress_blank = true;
    wp.suppress_nst = true;        // no "(static)", "[music]" tokens
    wp.initial_prompt = (prompt && *prompt) ? prompt : NULL;
    // At most two retries at a higher temperature (default five): a retry
    // costs a full decode, and a stubborn clip is not worth 20 s of CPU.
    wp.temperature_inc = 0.4f;
    // Nobody says more than ~5 words a second on the radio; a transcript far
    // longer than that is Whisper repeating itself.
    wp.max_tokens = p->n / RATE * 8 + 24;
    // Whisper normally encodes a full 30 s window; a radio transmission is a
    // few seconds. Size the window to the audio (1500 positions = 30 s) with
    // headroom — several times faster on short clips. --full-window disables.
    if (g_ctx_fit) {
        int ctxn = p->n / 320 + 128;
        if (ctxn < g_ctx_min) ctxn = g_ctx_min;
        if (ctxn < 1500) wp.audio_ctx = ctxn;
    }

    if (whisper_full(ctx, wp, p->s, p->n) != 0) return "transcription failed";

    int nseg = whisper_full_n_segments(ctx);
    for (int i = 0; i < nseg; i++) {
        float ns = whisper_full_get_segment_no_speech_prob(ctx, i);
        if (ns > *no_speech) *no_speech = ns;
        if (out && text_add(out, whisper_full_get_segment_text(ctx, i))) return "out of memory";
    }
    return NULL;
}

// join_speech appends detector segments i..j of p to out, with short pauses
// between them. Long stretches of squelch noise make Whisper repeat itself or
// invent words. Returns -1 when out of memory.
static int join_speech(const pcm_t *p, const long *sa, const long *sb, int i, int j, pcm_t *out) {
    for (int k = i; k <= j; k++) {
        if (out->n && pcm_silence(out, JOIN_PAUSE)) return -1;
        if (pcm_grow(out, (int)(sb[k] - sa[k]))) return -1;
        memcpy(out->s + out->n, p->s + sa[k], (size_t)(sb[k] - sa[k]) * sizeof(float));
        out->n += (int)(sb[k] - sa[k]);
    }
    return 0;
}

typedef struct {
    int i, j;          // its detector segments
    long len;          // its speech joined, in samples
    long off, end;     // where it sits in the audio of its joined call
    float talk;        // seconds of talk (without the detector's padding)
    int words;         // words the joined call placed in it
    int redo;          // run again on its own (REDO_*; 0: no)
    text_t text;
} turn_t;

enum { REDO_NONE, REDO_SHORT, REDO_TEST };
static const char *why[] = { "", "too few words", "test" };

// share_out hands the words of the joined call over turns t[0..nt-1] to the
// turns they were said in, and marks the turns that came back without
// (enough) words to be run again on their own. Where a word was said comes
// from the alignment of Whisper's attention with the audio (the context is
// made with dtw_token_timestamps), which, unlike timestamp tokens, does not
// change the text and holds with the small windows used here.
static const char *share_out(turn_t *t, int nt) {
    int nseg = whisper_full_n_segments(ctx), k = 0;
    whisper_token eot = whisper_token_eot(ctx);
    for (int s = 0; s < nseg; s++) {
        int ntok = whisper_full_n_tokens(ctx, s);
        for (int i = 0; i < ntok; i++) {
            whisper_token_data td = whisper_full_get_token_data(ctx, s, i);
            if (td.id >= eot) continue;    // not text
            const char *tt = whisper_full_get_token_text(ctx, s, i);
            // A word (a token starting with a space) goes to the turn it was
            // said in, the rest of its tokens with it. t_dtw is centiseconds.
            if (*tt == ' ' || !t[k].words) {
                long at = (long)(td.t_dtw * RATE / 100);
                for (k = 0; k + 1 < nt && at >= (t[k].end + t[k + 1].off) / 2; k++) ;
                t[k].words++;
                if (g_verbose) fprintf(stderr, "  %6.2f s turn %d:%s\n", (double)at / RATE, k + 1, tt);
            }
            if (text_put(&t[k].text, tt, strlen(tt))) return "out of memory";
        }
    }
    // About 2-3 words a second is radio talk. A turn that got none, or far
    // fewer, was (partly) left out of the joined call.
    for (k = 0; k < nt; k++) {
        if (g_test_redo == 0 || g_test_redo == k + 1) t[k].redo = REDO_TEST;
        else if (!t[k].words || t[k].words < t[k].talk * MIN_WPS) t[k].redo = REDO_SHORT;
        if (g_verbose)
            fprintf(stderr, "  turn %d: %d words in %.2f s of talk%s%s\n", k + 1, t[k].words, (double)t[k].talk,
                    t[k].redo ? ", run again: " : "", why[t[k].redo]);
    }
    return NULL;
}

// run_speech transcribes the speech the detector finds in p, split into
// talker turns at pauses of --turn-gap. Sets *speech_ms (0: no speech,
// nothing transcribed).
static const char *run_speech(const pcm_t *p, const char *prompt, float *no_speech, text_t *out, int *speech_ms) {
    struct whisper_vad_params vp = whisper_vad_default_params();
    vp.min_speech_duration_ms = 200;
    vp.speech_pad_ms = VAD_PAD_MS;
    *speech_ms = 0;
    struct whisper_vad_segments *segs = whisper_vad_segments_from_samples(vctx, vp, p->s, p->n);
    if (!segs) return NULL;
    int ns = whisper_vad_segments_n_segments(segs);
    if (ns < 1) ns = 0;
    long *sa = malloc((size_t)(ns + 1) * 2 * sizeof(long));   // segment starts, then ends
    if (!sa) { whisper_vad_free_segments(segs); return "out of memory"; }
    long *sb = sa + ns + 1;
    int n = 0;
    for (int i = 0; i < ns; i++) {
        // t0/t1 are in centiseconds
        long a = (long)(whisper_vad_segments_get_segment_t0(segs, i) * RATE / 100);
        long b = (long)(whisper_vad_segments_get_segment_t1(segs, i) * RATE / 100);
        if (a < 0) a = 0;
        if (b > p->n) b = p->n;
        if (b <= a) continue;
        sa[n] = a; sb[n] = b; n++;
        *speech_ms += (int)((b - a) * 1000 / RATE);
    }
    whisper_vad_free_segments(segs);
    if (n == 0) { free(sa); return NULL; }

    const char *res = NULL;
    if (g_turn_gap_ms <= 0) {      // --turn-gap 0: one call over all the speech
        pcm_t tp = {0};
        res = join_speech(p, sa, sb, 0, n - 1, &tp) ? "out of memory" : run_whisper(&tp, prompt, no_speech, out);
        free(tp.s);
        free(sa);
        return res;
    }

    // The detector pads speech on both sides, so the pause between two
    // segments is their gap plus both paddings (pauses shorter than that
    // come back as touching segments). Count a gap as a new turn from there.
    long split_gap = (long)(g_turn_gap_ms - 2 * VAD_PAD_MS) * RATE / 1000;
    if (split_gap < RATE / 50) split_gap = RATE / 50;
    turn_t *t = calloc((size_t)n, sizeof(turn_t));
    if (!t) { free(sa); return "out of memory"; }
    int nt = 0;
    for (int i = 0; i < n; nt++) {
        int j = i;
        long len = sb[i] - sa[i];
        while (j + 1 < n) {
            long next = len + JOIN_PAUSE + (sb[j + 1] - sa[j + 1]);
            if (sa[j + 1] - sb[j] >= split_gap) break;
            if (next > (long)TURN_MAX_S * RATE) break;   // a longer segment alone stays whole
            len = next;
            j++;
        }
        t[nt].i = i; t[nt].j = j; t[nt].len = len;
        t[nt].talk = (float)(len - (long)(j - i) * JOIN_PAUSE) / RATE - (float)(j - i + 1) * 2 * VAD_PAD_MS / 1000;
        if (g_verbose)
            fprintf(stderr, "turn %d: %.2f-%.2f s, %d segments, %.2f s of talk\n", nt + 1,
                    (double)sa[i] / RATE, (double)sb[j] / RATE, j - i + 1, (double)t[nt].talk);
        i = j + 1;
    }

    // One Whisper call over as many whole turns as fit in 28 s (nothing
    // straddles the 30 s window seam) is as fast as one call per recording,
    // and with the turns around it a short turn is heard better than alone.
    // But one call over several talkers (a unit, a pause, dispatch answering)
    // sometimes leaves one of them out, so each word is placed in the turn it
    // was said in (share_out) and a turn left without words is run again on
    // its own — alone, every turn comes back.
    int calls = 0;
    for (int c0 = 0; c0 < nt && !res;) {
        int c1 = c0;
        long len = t[c0].len;
        while (c1 + 1 < nt && len + JOIN_PAUSE + t[c1 + 1].len <= (long)TURN_MAX_S * RATE) len += JOIN_PAUSE + t[++c1].len;
        pcm_t tp = {0};
        for (int k = c0; k <= c1 && !res; k++) {
            if (join_speech(p, sa, sb, t[k].i, t[k].j, &tp)) res = "out of memory";
            t[k].end = tp.n;
            t[k].off = t[k].end - t[k].len;
        }
        if (!res) {
            if (g_verbose)
                fprintf(stderr, "call %d: turns %d-%d, %.2f s to Whisper\n", calls + 1, c0 + 1, c1 + 1, (double)tp.n / RATE);
            res = run_whisper(&tp, prompt, no_speech, c1 > c0 ? NULL : &t[c0].text);
            calls++;
            if (!res && c1 > c0) res = share_out(t + c0, c1 - c0 + 1);
        }
        free(tp.s);
        c0 = c1 + 1;
    }

    // Run the turns that lost words again, alone, as far as the calls allow.
    for (int k = 0; k < nt && !res; k++) {
        if (!t[k].redo) continue;
        if (calls >= MAX_CALLS) {
            if (g_verbose) fprintf(stderr, "turn %d: not run again (%s), %d calls made\n", k + 1, why[t[k].redo], calls);
            continue;
        }
        if (g_verbose) fprintf(stderr, "call %d: turn %d alone (%s)\n", calls + 1, k + 1, why[t[k].redo]);
        pcm_t tp = {0};
        text_t alone = {0};
        res = join_speech(p, sa, sb, t[k].i, t[k].j, &tp) ? "out of memory" : run_whisper(&tp, prompt, no_speech, &alone);
        calls++;
        free(tp.s);
        if (res) { free(alone.s); break; }
        free(t[k].text.s);
        t[k].text = alone;
    }

    // The turns' text, in order.
    for (int k = 0; k < nt; k++) {
        if (!res && t[k].text.s && text_add(out, t[k].text.s)) res = "out of memory";
        free(t[k].text.s);
    }
    free(t);
    free(sa);
    return res;
}

static void transcribe(const char *path, const char *prompt) {
    long t0 = now_ms();
    pcm_t p = {0};
    const char *err = decode_mrr(path, &p);
    if (err) { free(p.s); reply_error(err); return; }
    int audio_ms = (int)((long)p.n * 1000 / RATE);

    // With a speech detector loaded, a transmission without speech (squelch
    // noise, a key-up) is answered empty — Whisper would invent words for it.
    // Only the speech goes to Whisper (run_speech), and every second it does
    // not see is faster.
    int speech_ms = -1;
    float no_speech = 0;
    text_t text = {0};
    if (vctx && p.n > 0) {
        err = run_speech(&p, prompt, &no_speech, &text, &speech_ms);
        if (!err && speech_ms == 0) {
            free(p.s);
            free(text.s);
            fprintf(stdout, "{\"ok\":true,\"text\":\"\",\"speech_ms\":0,\"audio_ms\":%d,\"ms\":%ld}\n", audio_ms, now_ms() - t0);
            fflush(stdout);
            return;
        }
    } else {
        err = run_whisper(&p, prompt, &no_speech, &text);
    }
    free(p.s);
    if (err) { free(text.s); reply_error(err); return; }

    fputs("{\"ok\":true,\"text\":", stdout);
    json_str(stdout, text.s ? text.s : "");
    fprintf(stdout, ",\"no_speech\":%.3f,\"speech_ms\":%d,\"audio_ms\":%d,\"ms\":%ld}\n", no_speech, speech_ms, audio_ms, now_ms() - t0);
    fflush(stdout);
    free(text.s);
}

// set_aheads picks the attention heads that line words up with the audio for
// this model, by its size from the model file's header (whisper.cpp only
// knows them by name). Other models use the top half of the text layers.
static void set_aheads(const char *model, struct whisper_context_params *cp) {
    int32_t h[12] = {0};   // magic, n_vocab, audio ctx/state/head/layer, text ctx/state/head/layer, n_mels, ftype
    FILE *f = fopen(model, "rb");
    if (f) {
        if (fread(h, sizeof(int32_t), 12, f) != 12) memset(h, 0, sizeof(h));
        fclose(f);
    }
    int en = h[1] == 51864, layers = h[9], state = h[7], mels = h[10];
    enum whisper_alignment_heads_preset ps = WHISPER_AHEADS_N_TOP_MOST;
    if (mels == 80 && layers == 4 && state == 384) ps = en ? WHISPER_AHEADS_TINY_EN : WHISPER_AHEADS_TINY;
    else if (mels == 80 && layers == 6 && state == 512) ps = en ? WHISPER_AHEADS_BASE_EN : WHISPER_AHEADS_BASE;
    else if (mels == 80 && layers == 12 && state == 768) ps = en ? WHISPER_AHEADS_SMALL_EN : WHISPER_AHEADS_SMALL;
    else if (mels == 80 && layers == 24 && state == 1024) ps = en ? WHISPER_AHEADS_MEDIUM_EN : WHISPER_AHEADS_MEDIUM;
    else if (mels == 128 && layers == 32) ps = WHISPER_AHEADS_LARGE_V3;
    else if (mels == 128 && layers == 4) ps = WHISPER_AHEADS_LARGE_V3_TURBO;
    cp->dtw_aheads_preset = ps;
    cp->dtw_n_top = layers > 1 ? layers / 2 : 1;
}

static void usage(void) {
    fputs("usage: mrtranscribe --model FILE [--vad SILERO.bin] [--threads N] [--lang en] [--turn-gap MS] [--verbose]\n"
          "                    [--selftest | --file X.mrr [--prompt TEXT]]\n"
          "       requests on stdin: <file.mrr>\\t<prompt>\\n, one JSON reply line each\n", stderr);
}

int main(int argc, char **argv) {
    const char *model = NULL, *file = NULL, *prompt = "", *vad = NULL;
    int selftest = 0;
    for (int i = 1; i < argc; i++) {
        const char *a = argv[i];
        const char *v = i + 1 < argc ? argv[i + 1] : NULL;
        if (!strcmp(a, "--version")) { printf("mrtranscribe %s (whisper.cpp, opus %s)\n", MRT_VERSION, opus_get_version_string()); return 0; }
        else if (!strcmp(a, "--selftest")) selftest = 1;
        else if (!strcmp(a, "--model") && v) { model = v; i++; }
        else if (!strcmp(a, "--threads") && v) { g_threads = atoi(v); i++; }
        else if (!strcmp(a, "--lang") && v) { g_lang = v; i++; }
        else if (!strcmp(a, "--vad") && v) { vad = v; i++; }
        else if (!strcmp(a, "--full-window")) g_ctx_fit = 0;
        else if (!strcmp(a, "--min-window") && v) { g_ctx_min = atoi(v); i++; }
        else if (!strcmp(a, "--turn-gap") && v) { g_turn_gap_ms = atoi(v); i++; }
        else if (!strcmp(a, "--verbose")) g_verbose = 1;
        else if (!strcmp(a, "--test-redo") && v) { g_test_redo = atoi(v); i++; }
        else if (!strcmp(a, "--file") && v) { file = v; i++; }
        else if (!strcmp(a, "--prompt") && v) { prompt = v; i++; }
        else { usage(); return 2; }
    }
    if (!model) { usage(); return 2; }
    if (g_threads < 1) g_threads = 1;
    if (g_threads > 16) g_threads = 16;

    whisper_log_set(quiet_log, NULL);
    struct whisper_context_params cp = whisper_context_default_params();
    cp.use_gpu = false;
    // Where each word was said (share_out). This needs flash attention off,
    // which is also what makes a call independent of the one before: with it
    // on, whisper.cpp attends over the window rounded up to 256 positions,
    // and the positions past this call's window still hold the previous,
    // longer call's audio — a recording after a longer one came out garbled
    // or with a talker missing.
    cp.flash_attn = false;
    cp.dtw_token_timestamps = true;
    set_aheads(model, &cp);
    ctx = whisper_init_from_file_with_params(model, cp);
    if (!ctx) { fprintf(stderr, "cannot load model %s\n", model); reply_error("cannot load model"); return 1; }

    if (vad) {
        struct whisper_vad_context_params vcp = whisper_vad_default_context_params();
        vcp.n_threads = 1;
        vcp.use_gpu = false;
        vctx = whisper_vad_init_from_file_with_params(vad, vcp);
        if (!vctx) { fprintf(stderr, "cannot load VAD model %s\n", vad); reply_error("cannot load speech detector"); return 1; }
    }

    if (selftest) {
        float *z = calloc(RATE * 2, sizeof(float));
        struct whisper_full_params wp = whisper_full_default_params(WHISPER_SAMPLING_GREEDY);
        wp.n_threads = g_threads; wp.language = g_lang;
        wp.print_progress = false; wp.print_realtime = false; wp.print_timestamps = false;
        long t0 = now_ms();
        // Exercise both models, so a build using instructions this CPU lacks
        // fails here (the server then tries the next build) and not later.
        if (vctx) {
            struct whisper_vad_segments *segs = whisper_vad_segments_from_samples(vctx, whisper_vad_default_params(), z, RATE * 2);
            if (segs) whisper_vad_free_segments(segs);
        }
        int r = whisper_full(ctx, wp, z, RATE * 2);
        free(z);
        if (r != 0) { reply_error("selftest failed"); return 1; }
        printf("{\"ok\":true,\"text\":\"\",\"ms\":%ld}\n", now_ms() - t0);
        return 0;
    }
    if (file) { transcribe(file, prompt); whisper_free(ctx); return 0; }

    printf("{\"ready\":true}\n");
    fflush(stdout);
    char *line = NULL;
    size_t lcap = 0;
    ssize_t n;
    while ((n = getline(&line, &lcap, stdin)) > 0) {
        while (n && (line[n - 1] == '\n' || line[n - 1] == '\r')) line[--n] = 0;
        if (!n) continue;
        char *tab = strchr(line, '\t');
        const char *pr = "";
        if (tab) { *tab = 0; pr = tab + 1; }
        transcribe(line, pr);
    }
    free(line);
    whisper_free(ctx);
    return 0;
}
