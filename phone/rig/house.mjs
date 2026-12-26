// SPDX-License-Identifier: AGPL-3.0-or-later
//
// house.mjs: the household's side of the rig: homewren, homewren-phone and the web
// app in Chromium, set up through the same settings and addresses a
// household uses.

import { execFileSync, spawn } from 'node:child_process'
import { randomUUID } from 'node:crypto'
import { createReadStream, createWriteStream, existsSync, mkdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { createServer as http } from 'node:http'
import { createServer as httpsServer } from 'node:https'
import { createRequire } from 'node:module'
import net from 'node:net'
import { createInterface } from 'node:readline'
import tls from 'node:tls'
import { extname, join, normalize } from 'node:path'
import { RATE } from './sound.mjs'

export const PW = 'household-demo-1'
export const NUMBER = '+14165550142'
export const sleep = (ms) => new Promise((r) => setTimeout(r, ms))
export async function until(what, fn, ms = 15_000, every = 100) {
  let last
  for (const end = Date.now() + ms; Date.now() < end; await sleep(every)) {
    try {
      const v = await fn()
      if (v) return v
      last = null
    } catch (e) {
      last = e
    }
  }
  throw new Error(`gave up waiting for ${what}${last ? `: ${last.message.split('\n')[0]}` : ''}`)
}

const running = new Set()
export function run(name, dir, bin, args, env, stdio = 'ignore') {
  const p = spawn(bin, args, { env: { PATH: process.env.PATH, HOME: dir, ...env }, stdio: [stdio, 'pipe', 'pipe'] })
  p.name = name
  p.text = ''
  const file = createWriteStream(join(dir, name + '.log'), { flags: 'a' })
  for (const s of stdio === 'pipe' ? [p.stderr] : [p.stdout, p.stderr]) s.on('data', (d) => (file.write(d), (p.text = (p.text + d).slice(-200_000))))
  running.add(p)
  p.gone = new Promise((r) => p.on('exit', (code, sig) => (running.delete(p), (p.over = code ?? sig), r())))
  return p
}
export async function stop(p, sig = 'SIGTERM') {
  if (!p || p.over !== undefined) return
  p.kill(sig)
  await p.gone
}
export const stopAll = () => Promise.all([...running].map((p) => Promise.race([stop(p), sleep(4000).then(() => stop(p, 'SIGKILL'))])))

/** A CA of this run, and a certificate for all its names. */
export function makeCerts(dir) {
  const sh = (...a) => execFileSync('openssl', a, { cwd: dir, stdio: 'pipe' })
  sh('req', '-x509', '-newkey', 'ec', '-pkeyopt', 'ec_paramgen_curve:P-256', '-nodes', '-days', '2', '-subj', '/CN=Phone rig CA', '-keyout', 'ca.key', '-out', 'ca.pem')
  for (const [name, dns] of [['home', ['chat.home.test', 'app.home.test', 'phone.home.test']], ['carrier', ['sip.telnyx.test', 'api.telnyx.test', 'media.telnyx.test']]]) {
    sh('req', '-newkey', 'rsa:2048', '-nodes', '-subj', `/CN=${dns[0]}`, '-keyout', name + '.key', '-out', name + '.csr')
    writeFileSync(join(dir, name + '.ext'), `subjectAltName=${dns.map((d) => 'DNS:' + d).join(',')}\n`)
    sh('x509', '-req', '-in', name + '.csr', '-CA', 'ca.pem', '-CAkey', 'ca.key', '-CAcreateserial', '-days', '2', '-extfile', name + '.ext', '-out', name + '.pem')
  }
}

/** The phone company, in its own namespace. */
export class Carrier {
  constructor(dir, cfg) {
    this.events = []
    this.waiting = new Map()
    this.n = 0
    this.p = run('carrier', dir, 'ip', ['netns', 'exec', process.env.RIG_CARRIER, process.execPath, new URL('carrier.mjs', import.meta.url).pathname, JSON.stringify(cfg)], {}, 'pipe')
    createInterface({ input: this.p.stdout }).on('line', (l) => {
      const m = JSON.parse(l)
      if (m.id && ('ok' in m || 'error' in m)) {
        const w = this.waiting.get(m.id)
        this.waiting.delete(m.id)
        'error' in m ? w?.[1](new Error('carrier: ' + m.error)) : w?.[0](m.ok)
      } else this.events.push(m)
    })
  }
  do(op, arg = {}) {
    return new Promise((r, j) => {
      const id = 'r' + ++this.n
      this.waiting.set(id, [r, j])
      this.p.stdin.write(JSON.stringify({ id, op, ...arg }) + '\n')
    })
  }
  /** Waits for something to happen at the phone company, from mark on. */
  sees(event, ok = () => true, { from = 0, ms = 15_000 } = {}) {
    return until(`the phone company to see ${event}`, () => this.events.slice(from).find((e) => e.event === event && ok(e)), ms, 30)
  }
  get mark() {
    return this.events.length
  }
}

/** The household's server, bridge and app. */
export class House {
  constructor(dir, bin) {
    Object.assign(this, { dir, bin, tokens: {}, url: 'https://chat.home.test:8443', app: 'https://app.home.test:8080' })
    mkdirSync(join(dir, 'data'), { recursive: true })
    this.dbURL = (name) => process.env.RIG_DB.replace('NAME', name)
    this.db = `homewren_rig_${randomUUID().slice(0, 8)}`
  }
  psql(sql, db = 'postgres') {
    return execFileSync('psql', [this.dbURL(db), '-qAtc', sql], { encoding: 'utf8' }).trim()
  }
  async start() {
    this.psql(`CREATE DATABASE ${this.db}`)
    this.env = {
      DATABASE_URL: this.dbURL(this.db), HOMEWREN_DATA_DIR: join(this.dir, 'data'), HOMEWREN_DOMAIN: 'chat.home.test', HOMEWREN_LISTEN: '127.0.0.1:8443', HOMEWREN_PUBLIC_URL: this.url, HOMEWREN_WEB_URL: this.app,
      HOMEWREN_TLS_CERT: join(this.dir, 'home.pem'), HOMEWREN_TLS_KEY: join(this.dir, 'home.key'), HOMEWREN_ALLOW_REGISTER: 'true', HOMEWREN_AUTH_BURST: '1000', HOMEWREN_MEDIA_IPS: '127.0.0.1', HOMEWREN_MEDIA_UDP: '127.0.0.1:7882', HOMEWREN_MEDIA_TCP: '127.0.0.1:7881',
      ...(process.env.HOMEWREN_SPEECH_MODEL && { HOMEWREN_SPEECH_MODEL: process.env.HOMEWREN_SPEECH_MODEL }),
    }
    execFileSync(join(this.bin, 'homewren'), ['-create-admin', 'meera'], { env: { ...process.env, ...this.env }, input: PW + '\n', stdio: ['pipe', 'pipe', 'pipe'] })
    await this.serverUp()
    await this.serveApp()
    this.tlsFront()
  }
  async serverUp() {
    this.server = run('homewren', this.dir, join(this.bin, 'homewren'), [], this.env)
    await until('homewren', async () => {
      if (this.server.over !== undefined) throw new Error('homewren stopped: ' + this.server.text.slice(-400))
      return (await fetch(this.url + '/healthz')).ok
    })
  }
  /** The web app, from a server of its own, as in docker-compose.yml. */
  serveApp() {
    const root = join(this.bin, 'web')
    const mime = { '.html': 'text/html', '.js': 'text/javascript', '.css': 'text/css', '.svg': 'image/svg+xml', '.webmanifest': 'application/manifest+json', '.json': 'application/json', '.wasm': 'application/wasm', '.png': 'image/png' }
    const s = httpsServer({ cert: readFileSync(join(this.dir, 'home.pem')), key: readFileSync(join(this.dir, 'home.key')) }, (q, r) => {
      let f = join(root, normalize(decodeURIComponent(q.url.split('?')[0])))
      if (!f.startsWith(root) || !existsSync(f) || f === root + '/') f = join(root, 'index.html')
      r.writeHead(200, { 'content-type': mime[extname(f)] || 'application/octet-stream' })
      createReadStream(f).pipe(r)
    })
    this.closers = [s]
    return new Promise((r) => s.listen(8080, '127.0.0.1', r))
  }
  /** The reverse proxy a household puts before the bridge's webhook. */
  tlsFront() {
    const s = tls.createServer({ cert: readFileSync(join(this.dir, 'home.pem')), key: readFileSync(join(this.dir, 'home.key')) }, (c) => {
      const d = net.connect(8445, '127.0.0.1')
      for (const [a, b] of [[c, d], [d, c]]) a.on('error', () => {}).on('close', () => b.destroy()).pipe(b)
    })
    s.on('tlsClientError', () => {})
    s.listen(8444, '192.168.77.2')
    this.closers.push(s)
  }
  async call(who, method, path, body) {
    const token = this.tokens[who]
    const r = await fetch(this.url + '/v1' + path, { method, headers: { 'content-type': 'application/json', ...(token && { authorization: 'Bearer ' + token }) }, body: body && JSON.stringify(body) })
    const t = await r.text()
    if (!r.ok) throw Object.assign(new Error(`${method} ${path}: ${r.status} ${t}`), { status: r.status, code: JSON.parse(t || '{}').error?.code })
    return t && JSON.parse(t)
  }
  async person(username, display_name) {
    if (username !== 'meera') await this.call('', 'POST', '/auth/register', { username, password: PW, display_name })
    this.tokens[username] = (await this.call('', 'POST', '/auth/login', { username, password: PW, device_name: 'rig', platform: 'web' })).token
    if (username === 'meera') await this.call(username, 'PATCH', '/me', { display_name })
  }
  /** Registers the phone bridge for its owner, as README.md says. */
  async makeBridge(owner) {
    const r = await this.call(owner, 'POST', '/me/bridges', { net: 'tel', name: 'Phone', federated: false, reaches: ['sip.telnyx.test', 'api.telnyx.test', 'media.telnyx.test'] })
    await this.call('meera', 'PATCH', `/admin/bridges/${r.bridge.id}`, { allow_refused: true, allow_calls: true })
    return { id: r.bridge.id, token: r.token }
  }
  bridgeUp(name, b, { env = {}, config = {}, line = {}, sip = {}, texts = {} } = {}) {
    const dir = join(this.dir, name)
    mkdirSync(dir, { recursive: true })
    writeFileSync(join(dir, 'phone.json'), JSON.stringify({
      hfcp_url: this.url + '/v1', state_dir: 'state', webhook: { listen: '127.0.0.1:8445', public_url: 'https://phone.home.test' },
      lines: [{
        id: 'home', number: NUMBER, label: 'Home', provider: 'telnyx', voicemail: { after: '4s', max: '40s', silence: '4s' },
        sip: { server: 'sip.telnyx.test', user: 'hfcptest', media_ranges: ['203.0.113.11/32'], ...sip }, texts: { api: 'https://api.telnyx.test/v2', poll: '2s', ...texts }, ...line,
      }], ...config,
    }, null, 2))
    return run(name, this.dir, join(this.bin, 'homewren-phone'), ['-config', join(dir, 'phone.json')], {
      SSL_CERT_FILE: join(this.dir, 'ca.pem'), HOMEWREN_BRIDGE_TOKEN: b.token, HOMEWREN_PHONE_HOME_SIP_PASSWORD: 'correct horse battery', HOMEWREN_PHONE_HOME_API_KEY: this.apiKey, HOMEWREN_PHONE_HOME_WEBHOOK_KEY: this.publicKey, HOMEWREN_PHONE_WEBHOOK_SECRET: this.hookSecret, ...env,
    })
  }
  async close() {
    for (const s of this.closers || []) s.close(), s.closeAllConnections?.()
    await this.browsers?.close()
    try {
      this.psql(`DROP DATABASE IF EXISTS ${this.db} WITH (FORCE)`)
    } catch {}
  }
}

// ---------------------------------------------------------------------------
// The app in a browser, with an ear at its microphone and its loudspeaker

const { chromium } = createRequire(import.meta.url)(process.env.PLAYWRIGHT || join(execFileSync('npm', ['root', '-g'], { encoding: 'utf8' }).trim(), 'playwright'))

/** Runs in the page: tapes what the microphone gives the app, and what the
 *  app plays. Nothing of the app is changed: it gets the same tracks. */
function ears() {
  const tapes = (window.__tapes = [])
  const PCM = `registerProcessor('tape', class extends AudioWorkletProcessor {
    constructor() { super(); this.b = new Int16Array(4000); this.n = 0; this.s = 0; this.k = 0; this.sent = false }
    process([i]) {
      if (!this.sent) { this.sent = true; this.port.postMessage(currentTime) }
      const x = i[0]
      for (let j = 0; j < 128; j++) {
        this.s += x ? x[j] : 0
        if (++this.k === 6) {
          this.b[this.n++] = Math.max(-32768, Math.min(32767, this.s / 6 * 32768)); this.s = 0; this.k = 0
          if (this.n === 4000) { this.port.postMessage(this.b.buffer, [this.b.buffer]); this.b = new Int16Array(4000); this.n = 0 }
        }
      }
      return true
    }
  })`
  let ac
  const context = async () => {
    if (!ac) {
      ac = new AudioContext({ sampleRate: 48000 })
      ac.ready = ac.audioWorklet.addModule(URL.createObjectURL(new Blob([PCM], { type: 'text/javascript' })))
    }
    await ac.ready
    if (ac.state !== 'running') await ac.resume()
    return ac
  }
  const tape = async (track, kind) => {
    const c = await context()
    const src = c.createMediaStreamSource(new MediaStream([track]))
    const node = new AudioWorkletNode(c, 'tape')
    const t = { kind, chunks: [], t: 0 }
    tapes.push(t)
    node.port.onmessage = ({ data }) => {
      if (typeof data === 'number') {
        t.t = performance.timeOrigin + performance.now() - (c.currentTime - data) * 1000
      } else t.chunks.push(data)
    }
    src.connect(node)
    node.connect(c.createMediaStreamDestination()) // so that it runs; nobody hears it twice
  }
  const gum = navigator.mediaDevices.getUserMedia.bind(navigator.mediaDevices)
  navigator.mediaDevices.getUserMedia = async (x) => {
    const s = await gum(x)
    for (const t of s.getAudioTracks()) tape(t, 'mic')
    return s
  }
  const pcs = (window.__pcs = [])
  const PC = window.RTCPeerConnection
  window.RTCPeerConnection = class extends PC {
    constructor(...a) {
      super(...a)
      pcs.push(this)
      this.addEventListener('track', (e) => e.track.kind === 'audio' && tape(e.track, 'heard'))
    }
  }
  window.__tape = (kind, from = 0) => {
    const list = tapes.slice(from).filter((t) => t.kind === kind)
    return list.map((t) => {
      const all = new Uint8Array(t.chunks.reduce((n, c) => n + c.byteLength, 0))
      let at = 0
      for (const c of t.chunks) (all.set(new Uint8Array(c), at), (at += c.byteLength))
      let s = ''
      for (let i = 0; i < all.length; i += 32768) s += String.fromCharCode(...all.subarray(i, i + 32768))
      return { t: t.t, pcm: btoa(s) }
    })
  }
  window.__stats = async () => {
    const out = []
    for (const pc of pcs) if (pc.connectionState === 'connected') for (const r of (await pc.getStats()).values()) if (/^(in|out)bound-rtp$|^remote-inbound-rtp$|^candidate-pair$/.test(r.type)) out.push({ ...r })
    return out
  }
}

export class Browsers {
  constructor(dir, app) {
    Object.assign(this, { dir, app, all: new Map(), trouble: [] })
  }
  /** One browser per microphone: the sound it hears is said by `voice`. */
  async browser(voice) {
    if (!this.all.has(voice))
      this.all.set(voice, chromium.launch({ args: ['--no-sandbox', '--use-fake-ui-for-media-stream', '--use-fake-device-for-media-stream', `--use-file-for-fake-audio-capture=${join(this.dir, 'sound', voice + '-48k.wav')}`, '--autoplay-policy=no-user-gesture-required'] }))
    return this.all.get(voice)
  }
  async open(house, who, { phone, voice = 'mic', lang = 'en-CA' } = {}) {
    const cx = await (await this.browser(voice)).newContext({ viewport: phone ? { width: 390, height: 844 } : { width: 1280, height: 800 }, isMobile: !!phone, hasTouch: !!phone, deviceScaleFactor: 2, colorScheme: 'light', ignoreHTTPSErrors: true, bypassCSP: true, locale: lang, timezoneId: 'America/Toronto', permissions: ['microphone', 'camera', 'clipboard-read', 'clipboard-write'] })
    cx.setDefaultTimeout(15_000)
    const p = await cx.newPage()
    p.who = who
    await p.addInitScript(ears)
    p.on('pageerror', (e) => this.trouble.push(`${who}: ${e.message}`))
    await p.goto(this.app)
    await p.getByLabel('Server', { exact: true }).fill(house.url)
    await p.getByLabel('Username').fill(who)
    await p.getByLabel('Password', { exact: true }).fill(PW)
    await p.getByRole('button', { name: 'Sign in', exact: true }).click()
    await p.getByRole('complementary', { name: 'Conversations' }).waitFor()
    return p
  }
  async close() {
    for (const b of this.all.values()) await (await b).close().catch(() => {})
  }
}

/** What a page taped: a list of {x, t}, like sound.mjs wants them. */
export async function tapes(p, kind, from = 0) {
  return (await p.evaluate(([k, f]) => window.__tape(k, f), [kind, from])).map(({ t, pcm }) => {
    const b = Buffer.from(pcm, 'base64'), x = new Float32Array(b.length >> 1)
    for (let i = 0; i < x.length; i++) x[i] = b.readInt16LE(2 * i) / 32768
    return { t, x, seconds: x.length / RATE }
  })
}
