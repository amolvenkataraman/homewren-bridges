// SPDX-License-Identifier: AGPL-3.0-or-later
//
// sound.mjs: known sounds, and finding them again in a recording: is it the
// same sound, how late did it come, and how much of it is missing.

import { execFileSync } from 'node:child_process'
import { readFileSync, writeFileSync } from 'node:fs'

export const RATE = 8000

/** What the people in the rig say. Read aloud by espeak-ng, so it is speech:
 *  browsers and codecs treat a test tone as noise. */
export const LINES = {
  mic: ['en-gb+f3', 'Hello, this is Meera. I am calling about the appointment on Thursday. Could we move it to half past four? Paati has her piano lesson in the morning, and Leo finishes school at three. Yes, the seventeenth is fine too. We will bring the yellow folder, and the letter from the hospital. My number is on your screen.'],
  person: ['en-us+m3', 'Good morning, Maple Street Clinic, Jordan speaking. Let me look that up for you. I have a free place on Friday at nine, or on Monday just after lunch. The doctor asks everybody to come ten minutes early. Please bring your health card, and a list of the medicines you take. Is there anything else I can help you with today?'],
  mailbox: ['en-us+f2', 'You have reached the mailbox of Sam. Please leave a message after the tone.'],
  bye: ['en-us+m3', 'Thank you. Good bye.'],
  menu: ['en-us+f2', 'For opening hours, press one. For the pharmacy, press two.'],
  early: ['en-us+f2', 'Please hold while we connect you.'],
  message: ['en-us+m3', 'Hello Meera, this is Jordan from the clinic. Your new glasses are ready. You can collect them any day before six. Good bye.'],
}

const sh = (bin, args) => execFileSync(bin, args, { stdio: ['ignore', 'ignore', 'pipe'] })

/** Makes every line as an 8 kHz file for the phone company and a 48 kHz one for a microphone. */
export function makeSounds(dir) {
  for (const [name, [voice, words]] of Object.entries(LINES)) {
    const raw = `${dir}/${name}-raw.wav`
    sh('espeak-ng', ['-v', voice, '-s', '150', '-w', raw, words])
    const beep = name === 'mailbox' ? ['-f', 'lavfi', '-i', 'sine=frequency=1000:duration=0.6'] : []
    const graph = beep.length ? '[0]highpass=200,lowpass=3400,volume=0.8,apad=pad_dur=0.3[a];[1]volume=0.3[b];[a][b]concat=n=2:v=0:a=1' : 'highpass=200,lowpass=3400,volume=0.8,apad=pad_dur=0.5'
    sh('ffmpeg', ['-y', '-loglevel', 'error', '-i', raw, ...beep, ...(beep.length ? ['-filter_complex', graph] : ['-af', graph]), '-ar', '8000', '-ac', '1', '-c:a', 'pcm_s16le', `${dir}/${name}.wav`])
    sh('ffmpeg', ['-y', '-loglevel', 'error', '-i', raw, '-af', 'lowpass=3400,volume=0.8,apad=pad_dur=0.5', '-ar', '48000', '-ac', '1', '-c:a', 'pcm_s16le', `${dir}/${name}-48k.wav`])
  }
}

/** Reads a 16-bit mono WAV file. */
export function readWav(file) {
  const b = readFileSync(file)
  let at = 12
  while (at + 8 <= b.length && b.toString('latin1', at, at + 4) !== 'data') at += 8 + b.readUInt32LE(at + 4)
  const data = b.subarray(Math.min(at + 8, b.length))
  const out = new Float32Array(data.length >> 1)
  for (let i = 0; i < out.length; i++) out[i] = data.readInt16LE(2 * i) / 32768
  return out
}

/** Any sound file, through ffmpeg. */
export function decode(file) {
  const b = execFileSync('ffmpeg', ['-loglevel', 'error', '-i', file, '-ar', String(RATE), '-ac', '1', '-f', 's16le', '-'], { maxBuffer: 1 << 28 })
  const out = new Float32Array(b.length >> 1)
  for (let i = 0; i < out.length; i++) out[i] = b.readInt16LE(2 * i) / 32768
  return out
}

export function writeWav(file, x) {
  const b = Buffer.alloc(44 + 2 * x.length)
  b.write('RIFF', 0)
  b.writeUInt32LE(36 + 2 * x.length, 4)
  b.write('WAVEfmt ', 8)
  b.writeUInt32LE(16, 16)
  b.writeUInt16LE(1, 20)
  b.writeUInt16LE(1, 22)
  b.writeUInt32LE(RATE, 24)
  b.writeUInt32LE(2 * RATE, 28)
  b.writeUInt16LE(2, 32)
  b.writeUInt16LE(16, 34)
  b.write('data', 36)
  b.writeUInt32LE(2 * x.length, 40)
  x.forEach((v, i) => b.writeInt16LE(Math.max(-32768, Math.min(32767, Math.round(v * 32768))), 44 + 2 * i))
  writeFileSync(file, b)
}

function fft(re, im, inv) {
  const n = re.length
  for (let i = 1, j = 0; i < n; i++) {
    let bit = n >> 1
    for (; j & bit; bit >>= 1) j ^= bit
    j ^= bit
    if (i < j) {
      ;[re[i], re[j]] = [re[j], re[i]]
      ;[im[i], im[j]] = [im[j], im[i]]
    }
  }
  for (let len = 2; len <= n; len <<= 1) {
    const a = ((inv ? 2 : -2) * Math.PI) / len
    const wr = Math.cos(a), wi = Math.sin(a)
    for (let i = 0; i < n; i += len) {
      let cr = 1, ci = 0
      for (let k = 0; k < len / 2; k++) {
        const p = i + k, q = p + len / 2
        const tr = re[q] * cr - im[q] * ci, ti = re[q] * ci + im[q] * cr
        re[q] = re[p] - tr
        im[q] = im[p] - ti
        re[p] += tr
        im[p] += ti
        ;[cr, ci] = [cr * wr - ci * wi, cr * wi + ci * wr]
      }
    }
  }
}

/** How well a piece of a fits in b at every place: [best place, likeness 0..1]. */
function find(piece, b) {
  let n = 1
  while (n < b.length + piece.length) n <<= 1
  const ar = new Float64Array(n), ai = new Float64Array(n), br = new Float64Array(n), bi = new Float64Array(n)
  ar.set(piece)
  br.set(b)
  fft(ar, ai)
  fft(br, bi)
  for (let i = 0; i < n; i++) {
    const r = ar[i] * br[i] + ai[i] * bi[i], m = ar[i] * bi[i] - ai[i] * br[i]
    ar[i] = r
    ai[i] = m
  }
  fft(ar, ai, true)
  let e = 0
  for (const v of piece) e += v * v
  const sum = new Float64Array(b.length + 1)
  for (let i = 0; i < b.length; i++) sum[i + 1] = sum[i] + b[i] * b[i]
  let at = 0, like = 0
  for (let i = 0; i + piece.length <= b.length; i++) {
    const c = ar[i] / n / Math.sqrt(e * (sum[i + piece.length] - sum[i]) + 1e-6)
    if (Math.abs(c) > like) [at, like] = [i, Math.abs(c)]
  }
  return [at, like]
}

const rms = (x) => Math.sqrt(x.reduce((s, v) => s + v * v, 0) / (x.length || 1))
const median = (x) => [...x].sort((a, b) => a - b)[x.length >> 1]

/**
 * Compares what was said (sent) with what arrived (got); both are
 * {x: samples, t: the wall clock at the first one, in ms}. Every quarter
 * second of speech is looked for. Answers: found (the share that arrived),
 * ms (how late, the median), worst (the latest), gap (the longest stretch
 * that is missing, in ms), same (is it the same sound at all).
 */
export function compare(sent, got, { most = 1500, every = 0.25, from = 0 } = {}) {
  const win = Math.round(0.3 * RATE), step = Math.round(every * RATE)
  const loud = rms(sent.x) * 0.5
  const lags = []
  let asked = 0, run = 0, gap = 0
  for (let i = Math.round(from * RATE); i + win <= sent.x.length; i += step) {
    const piece = sent.x.subarray(i, i + win)
    if (rms(piece) < loud) continue
    const at = sent.t + (1000 * i) / RATE // when it was said
    const a = Math.round(((at - 150 - got.t) * RATE) / 1000), z = a + Math.round(((most + 150) * RATE) / 1000) + win
    if (z > got.x.length || a < 0) continue // said before or after the recording
    asked++
    const [k, like] = find(piece, got.x.subarray(a, z))
    if (like > 0.55) {
      lags.push(((a + k) * 1000) / RATE + got.t - at)
      run = 0
    } else gap = Math.max(gap, (run += every * 1000))
  }
  const ms = lags.length ? Math.round(median(lags)) : NaN
  const near = lags.filter((l) => Math.abs(l - ms) < 250)
  return { asked, found: asked ? near.length / asked : 0, ms, worst: Math.round(Math.max(...near)), gap, same: asked > 3 && near.length / asked > 0.6 }
}

/** How much of a tone is in a recording: seconds in which it dominates, and when they begin. */
export function tone(x, freq, { win = 0.05, share = 0.5 } = {}) {
  const n = Math.round(win * RATE), w = (2 * Math.PI * freq) / RATE
  const starts = []
  let on = false, total = 0
  for (let i = 0; i + n <= x.length; i += n) {
    let c = 0, s = 0, e = 0
    for (let k = 0; k < n; k++) {
      c += x[i + k] * Math.cos(w * k)
      s += x[i + k] * Math.sin(w * k)
      e += x[i + k] ** 2
    }
    const hit = e / n > 1e-5 && (2 * (c * c + s * s)) / (n * e) > share
    if (hit) total += win
    if (hit && !on) starts.push((i / RATE))
    on = hit
  }
  return { seconds: total, starts }
}
export const loudness = rms
