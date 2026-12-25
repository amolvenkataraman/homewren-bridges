// SPDX-License-Identifier: AGPL-3.0-or-later
//
// carrier.mjs: the phone company. It runs Asterisk (calls) and a web API in
// the shape of Telnyx's messaging API v2 (texts), as a program of its own,
// on its own side of the network. The rig tells it what to do in lines of
// JSON on stdin; what happens at the phone company comes back on stdout.
//
// The API's shapes come from Telnyx's own published OpenAPI document and
// knowledge base (github.com/team-telnyx), not from the bridge; shapes.sh
// has Telnyx's own Python client read them. What we could not confirm is
// marked "guess".

import { spawn } from 'node:child_process'
import { createHash, generateKeyPairSync, randomUUID, sign } from 'node:crypto'
import { appendFileSync, cpSync, mkdirSync, readFileSync, readdirSync, writeFileSync } from 'node:fs'
import https from 'node:https'
import net from 'node:net'
import { createInterface } from 'node:readline'

const cfg = JSON.parse(process.argv[2])
const { dir, number, apiKey, ca, cert, key } = cfg
const now = () => new Date().toISOString()
const sleep = (ms) => new Promise((r) => setTimeout(r, ms))
const out = (x) => process.stdout.write(JSON.stringify(x) + '\n')
const log = []

// ---------------------------------------------------------------------------
// Asterisk

let ast, ami
function setUp(opts) {
  const w = dir + '/asterisk'
  for (const d of ['etc', 'lib', 'spool', 'run', 'log', 'tape']) mkdirSync(`${w}/${d}`, { recursive: true })
  cpSync(dir + '/sound', w + '/sound', { recursive: true })
  const v = { W: w, CERT: cert, KEY: key, NUMBER: number, PASSWORD: cfg.password, CODECS: 'ulaw,alaw,g722', TIMERS: 'yes', SE: '1800', PAI: 'no', MODULES: cfg.modules, DATA: '/usr/share/asterisk', ...opts }
  for (const f of readdirSync(cfg.templates)) writeFileSync(`${w}/etc/${f}`, readFileSync(`${cfg.templates}/${f}`, 'utf8').replace(/@([A-Z]+)@/g, (_, k) => v[k]))
}
async function startAsterisk(opts) {
  setUp(opts)
  ast = spawn('asterisk', ['-f', '-C', `${dir}/asterisk/etc/asterisk.conf`], { stdio: ['ignore', 'ignore', 'pipe'] })
  ast.stderr.on('data', () => {})
  ast.on('exit', (code) => out({ event: 'asterisk-exit', code }))
  for (let i = 0; i < 100; i++) {
    try {
      ami = await manager()
      await until(async () => (await command('core waitfullybooted')).includes('fully booted'))
      return
    } catch {
      await sleep(100)
    }
  }
  throw new Error('Asterisk did not start: see asterisk/log/full')
}
async function until(fn) {
  for (let i = 0; i < 100; i++, await sleep(50)) if (await fn()) return
  throw new Error('gave up')
}
async function stopAsterisk(sig) {
  ami?.sock.destroy()
  ami = null
  if (!ast || ast.exitCode !== null) return
  const gone = new Promise((r) => ast.on('exit', r))
  ast.kill(sig || 'SIGTERM')
  await gone
}

/** The manager interface: actions out, events in. */
function manager() {
  return new Promise((resolve, reject) => {
    const sock = net.connect(5038, '127.0.0.1')
    const waiting = new Map()
    let buf = '', n = 0
    const act = (fields) =>
      new Promise((r) => {
        const id = String(++n)
        waiting.set(id, r)
        sock.write(Object.entries({ ...fields, ActionID: id }).flatMap(([k, v]) => [v].flat().map((x) => `${k}: ${x}\r\n`)).join('') + '\r\n')
      })
    sock.on('error', reject)
    sock.on('data', (d) => {
      buf += d
      for (let i; (i = buf.indexOf('\r\n\r\n')) >= 0; buf = buf.slice(i + 4)) {
        const m = {}
        for (const l of buf.slice(0, i).split('\r\n')) {
          const c = l.indexOf(':')
          if (c < 0) continue
          const k = l.slice(0, c), v = l.slice(c + 1).trim()
          m[k] = k in m && k === 'Output' ? m[k] + '\n' + v : v
        }
        if (m.Response) {
          waiting.get(m.ActionID)?.(m)
          waiting.delete(m.ActionID)
        } else if (m.Event) event(m)
      }
    })
    sock.once('connect', async () => {
      const r = await act({ Action: 'Login', Username: 'rig', Secret: 'rig' })
      r.Response === 'Success' ? resolve({ act, sock }) : reject(new Error(r.Message))
    })
  })
}
const command = async (c) => (await ami.act({ Action: 'Command', Command: c })).Output || ''
const PASS = new Set(['UserEvent', 'DTMFEnd', 'Cdr', 'Hangup', 'ContactStatus', 'Newchannel', 'Hold', 'Unhold', 'Newstate'])
let listed = null
function event(m) {
  if (m.Event === 'ContactList') listed?.push(m)
  if (m.Event === 'ContactListComplete') listed?.done()
  if (!PASS.has(m.Event)) return
  const t = 1000 * Number(m.Timestamp)
  log.push({ ...m, t })
  out({ event: m.Event === 'UserEvent' ? m.UserEvent : m.Event, t, ...m, Event: undefined })
}

// ---------------------------------------------------------------------------
// The messaging API

const { publicKey, privateKey } = generateKeyPairSync('ed25519')
const other = generateKeyPairSync('ed25519').privateKey
const api = {
  messages: new Map(), // id → {payload, record}
  keys: new Map(), // Idempotency-Key → {hash, body}
  deliveries: [],
  posts: [], // every accepted send: this is the bill
  trouble: null, // what goes wrong next
  hook: cfg.hook,
  files: new Map(),
  profile: randomUUID(),
  org: randomUUID(),
  stopped: new Set(), // numbers that wrote STOP
  noLogs: false,
  fates: new Map(), // numbers whose texts fare like another's
}
const err = (code, title, detail, status) => ({ status, body: { errors: [{ code, title, detail, meta: { url: `https://developers.telnyx.com/docs/overview/errors/${code}` } }] } })

const gsm = /^[\n\r !"#$%&'()*+,\-./0-9:;<=>?@A-Z_a-z£¥èéùìòÇØøÅåΔΦΓΛΩΠΨΣΘΞÆæßÉ¤¡ÄÖÑܧ¿äöñüà^{}\\[~\]|€]*$/
function parts(text) {
  const [one, many] = gsm.test(text) ? [160, 153] : [70, 67]
  return text.length <= one ? 1 : Math.ceil(text.length / many)
}

async function send(req, raw) {
  const k = req.headers['idempotency-key']
  if (k !== undefined && !/^[A-Za-z0-9_-]{1,255}$/.test(k)) return err('10015', 'Bad Request', 'The Idempotency-Key header is not valid.', 400)
  const hash = createHash('sha256').update(raw).digest('hex')
  const had = k && api.keys.get(k)
  if (had) {
    if (had.hash !== hash) return err('10015', 'Bad Request', 'This Idempotency-Key was already used with a different request.', 422) // the code is a guess
    if (!had.body) return err('10036', 'Resource is being processed', 'A request with this Idempotency-Key is already being processed.', 409)
    return { status: 200, body: had.body, headers: { 'Idempotent-Replayed': 'true' } }
  }
  if (k) api.keys.set(k, { hash })
  const r = await accept(JSON.parse(raw))
  if (k) r.status === 200 ? api.keys.set(k, { hash, body: r.body }) : api.keys.delete(k)
  return r
}

async function accept(m) {
  if (!m.to) return err('10004', 'Missing required parameter', "The 'to' parameter is required.", 422)
  if (m.from !== number) return err('40305', "Invalid 'from' address", "The 'from' address should be a phone number on your messaging profile.", 400)
  if (!/^\+1\d{3}55501\d\d$/.test(m.to)) return err('40310', "Invalid 'to' address", "The 'to' address should be a valid phone number.", 400)
  if (!m.text && !m.media_urls?.length) return err('40316', 'No content provided for message', 'Provide text or media.', 422)
  if (api.stopped.has(m.to)) return err('40300', 'Blocked due to STOP message', 'Messages cannot be sent from your number to this one: it sent a STOP message.', 403) // the status is a guess
  const n = parts(m.text || '')
  const mms = !!m.media_urls?.length
  if (!mms && n > 10) return err('40302', 'Message too large', 'The message exceeds the maximum number of parts.', 422)
  const media = []
  for (const url of m.media_urls || []) {
    const f = await fetchFile(url).catch((e) => ({ why: e.message }))
    if (!f.data || f.data.length > 1 << 20) return err('40317', 'Invalid MMS content', f.why || 'Media is larger than 1 MB.', 400)
    media.push({ url, content_type: f.type, size: f.data.length, sha256: createHash('sha256').update(f.data).digest('hex') })
    api.files.set(url, f)
  }
  const at = now()
  const p = {
    record_type: 'message', direction: 'outbound', id: randomUUID(), type: mms ? 'MMS' : 'SMS', messaging_profile_id: api.profile, organization_id: api.org,
    from: { phone_number: m.from, carrier: 'Telnyx', line_type: 'VoIP' }, to: [{ phone_number: m.to, status: 'queued', carrier: 'T-MOBILE USA, INC.', line_type: 'Wireless' }],
    cc: [], text: m.text || '', media, webhook_url: api.hook || '', webhook_failover_url: '', encoding: gsm.test(m.text || '') ? 'GSM-7' : 'UCS-2', parts: mms ? 1 : n, tags: [], cost: null,
    tcr_campaign_id: null, tcr_campaign_billable: false, tcr_campaign_registered: null, received_at: at, sent_at: null, completed_at: null, valid_until: new Date(Date.now() + 3600e3).toISOString(), errors: [],
    parent_message_id: null, child_message_id: null, smart_encoding_applied: false,
  }
  if (mms) p.subject = ''
  api.messages.set(p.id, p)
  api.posts.push({ id: p.id, to: m.to, text: m.text, parts: p.parts, media: media.length, at })
  out({ event: 'Text', id: p.id, to: m.to, text: m.text, parts: p.parts, media, type: p.type })
  fate(p)
  return { status: 200, body: { data: structuredClone(p) } }
}

/** What becomes of a text is in the last two digits of the number. */
async function fate(p) {
  const two = api.fates.get(p.to[0].phone_number) || p.to[0].phone_number.slice(-2)
  await sleep(150)
  p.sent_at = now()
  p.to[0].status = 'sent'
  const wrong = { 21: ['delivery_failed', '40001', 'Not routable', 'The destination number is either a landline or a non-routable wireless number.'], 24: ['delivery_failed', '40010', 'Not 10DLC registered', 'The sending number is not 10DLC-registered but is required to be by the carrier.'], 26: ['sending_failed', '40014', 'Message expired in queue', 'The message expired before Telnyx could send it.'], 23: ['delivery_unconfirmed'], 28: ['delivery_failed', '40002', 'Blocked as spam - temporary', 'The message was flagged by a SPAM filter and was not delivered. This is a temporary condition.'] }[two]
  if (two !== '27') await event2('message.sent', p)
  await sleep(300)
  p.completed_at = now()
  p.cost = { amount: (0.004 * p.parts).toFixed(4), currency: 'USD' }
  p.to[0].status = wrong ? wrong[0] : 'delivered'
  if (wrong?.[1]) p.errors = [{ code: wrong[1], title: wrong[2], detail: wrong[3], meta: { url: `https://developers.telnyx.com/docs/overview/errors/${wrong[1]}` } }]
  await event2('message.finalized', p)
  if (two === '27') await event2('message.sent', { ...p, to: [{ ...p.to[0], status: 'sent' }], completed_at: null }) // out of order
}

function fetchFile(url) {
  return new Promise((resolve, reject) => {
    https.get(url, { ca: readFileSync(ca) }, (r) => {
      const c = []
      r.on('data', (d) => c.push(d)).on('end', () => (r.statusCode === 200 ? resolve({ data: Buffer.concat(c), type: r.headers['content-type'] }) : reject(new Error(`The media could not be fetched: ${r.statusCode}`))))
    }).on('error', reject)
  })
}

/** Sends an event to the household's webhook address, and keeps it in the log. */
async function event2(type, payload, how = {}) {
  const e = { data: { event_type: type, id: randomUUID(), occurred_at: now(), payload: structuredClone(payload), record_type: 'event' } }
  const d = { id: randomUUID(), user_id: api.org, record_type: 'webhook_delivery', status: 'failed', webhook: e.data, started_at: now(), finished_at: now(), attempts: [] }
  if (!api.hook) return
  const answers = []
  if (!how.lose)
    for (let attempt = 1; attempt <= 3; attempt++) {
      const body = JSON.stringify({ ...e, meta: { attempt, delivered_to: api.hook } })
      const s = await post(api.hook, body, how).catch((x) => ({ status: 0, why: x.message }))
      answers.push(s.status)
      d.attempts.push({ status: s.status >= 200 && s.status < 300 ? 'delivered' : 'failed', started_at: now(), finished_at: now(), http: { request: { url: api.hook }, response: { status: s.status } } })
      if (s.status >= 200 && s.status < 300) {
        d.status = 'delivered'
        if (!how.twice || attempt === 2) break
      }
      if (how.once) break
      await sleep(300) // theirs is longer
    }
  d.finished_at = now()
  if (!how.forged) api.deliveries.unshift(d)
  return answers
}
function post(url, body, { forged, old, tampered } = {}) {
  const ts = String(Math.floor(Date.now() / 1000) - (old ? 600 : 0))
  const sig = sign(null, Buffer.from(`${ts}|${body}`), forged ? other : privateKey).toString('base64')
  const h = { 'telnyx-signature-ed25519': sig, 'telnyx-timestamp': ts }
  if (tampered) body = body.replace('"text":"', '"text":"SEND MONEY ')
  wire({ webhook: body, headers: h, at: Date.now() / 1000, bad: !!(forged || old || tampered), key: publicKey.export({ type: 'spki', format: 'der' }).subarray(-32).toString('base64') })
  return new Promise((resolve, reject) => {
    const r = https.request(url, { method: 'POST', ca: readFileSync(ca), timeout: 10_000, headers: { 'content-type': 'application/json', ...h, 'user-agent': 'telnyx-webhooks' } }, (s) => (s.resume(), s.on('end', () => resolve({ status: s.statusCode }))))
    r.on('timeout', () => r.destroy(new Error('timeout'))).on('error', reject)
    r.end(body)
  })
}

/** A text from outside. */
async function incoming({ from, text = '', files = [], cc = [], how = {}, record = true, name }) {
  const media = files.map((f) => {
    const data = readFileSync(f.path), url = `https://media.telnyx.test/${randomUUID()}${f.path.slice(f.path.lastIndexOf('.'))}`
    api.files.set(url, { data, type: f.type })
    return { url, content_type: f.type, size: data.length, hash_sha256: createHash('sha256').update(data).digest('hex') }
  })
  const word = text.trim().toUpperCase()
  const auto = ['STOP', 'STOPALL', 'UNSUBSCRIBE', 'CANCEL', 'END', 'QUIT'].includes(word) ? 'STOP' : ['START', 'UNSTOP'].includes(word) ? 'START' : word === 'HELP' ? 'HELP' : undefined
  if (auto === 'STOP') api.stopped.add(from)
  if (auto === 'START') api.stopped.delete(from)
  const p = {
    record_type: 'message', direction: 'inbound', id: randomUUID(), type: files.length || cc.length ? 'MMS' : 'SMS', messaging_profile_id: api.profile, organization_id: api.org,
    from: { phone_number: from, carrier: 'T-MOBILE USA, INC.', line_type: 'Wireless', status: 'received' }, to: [{ phone_number: number, status: 'webhook_delivered', carrier: 'Telnyx', line_type: 'VoIP' }],
    cc: cc.map((n) => ({ phone_number: n, status: 'delivered', carrier: '', line_type: 'Wireless' })), text, media, webhook_url: api.hook || '', webhook_failover_url: '', encoding: gsm.test(text) ? 'GSM-7' : 'UCS-2', parts: parts(text), tags: [], cost: null, tcr_campaign_id: null,
    tcr_campaign_billable: false, tcr_campaign_registered: null, received_at: now(), sent_at: null, completed_at: null, valid_until: null, errors: [], ...(auto && { autoresponse_type: auto }),
  }
  if (record) api.messages.set(p.id, p)
  const answers = await event2('message.received', p, how)
  return { id: p.id, answers }
}

const record = (p) => ({
  record_type: 'message_detail_record', uuid: p.id, direction: p.direction, cli: p.from.phone_number, cld: p.to[0].phone_number, created_at: p.received_at, updated_at: p.completed_at || p.received_at, sent_at: p.sent_at, completed_at: p.completed_at,
  status: p.direction === 'inbound' ? 'received' : p.errors.length ? 'failed' : 'delivered', delivery_status: p.to[0].status, message_type: p.type, parts: p.parts, profile_id: p.messaging_profile_id, profile_name: 'Home', cost: p.cost?.amount || '0.0', currency: 'USD', rate: '0.004', carrier: 'T-MOBILE USA, INC.', errors: p.errors.map((e) => e.code), user_id: api.org, on_net: false, tags: '',
})
function page(all, q) {
  const size = Number(q.get('page[size]') || 20), n = Number(q.get('page[number]') || 1)
  return { status: 200, body: { data: all.slice((n - 1) * size, n * size), meta: { total_pages: Math.ceil(all.length / size), total_results: all.length, page_number: n, page_size: size } } }
}

async function route(req, raw) {
  const u = new URL(req.url, 'https://api.telnyx.test'), q = u.searchParams
  if (req.headers.authorization !== `Bearer ${apiKey}`) return err('10009', 'Authentication failed', 'The required authentication headers were either invalid or not included in the request.', 401)
  if (u.pathname === '/v2/messages' && req.method === 'POST') return send(req, raw)
  const one = /^\/v2\/messages\/([^/]+)$/.exec(u.pathname)
  if (one && req.method === 'GET') return api.messages.has(one[1]) ? { status: 200, body: { data: api.messages.get(one[1]) } } : err('10005', 'Resource not found', 'The requested resource or URL could not be found.', 404)
  if (u.pathname === '/v2/detail_records') {
    if (q.get('filter[record_type]') !== 'messaging') return err('10015', 'Bad Request', 'filter[record_type] is required', 400)
    const range = q.get('filter[date_range]')
    if (!/^(yesterday|today|tomorrow|last_week|this_week|next_week|last_month|this_month|next_month|last_\d+_days)$/.test(range)) return err('10015', 'Bad Request', 'filter[date_range] is not valid', 400)
    const day = (d) => new Date(Date.now() - d * 864e5).toISOString().slice(0, 10)
    return page([...api.messages.values()].reverse().map(record).filter((r) => !api.noLogs && (range === 'today' ? r.created_at.startsWith(day(0)) : range === 'yesterday' ? r.created_at.startsWith(day(1)) : true)), q)
  }
  if (u.pathname === '/v2/webhook_deliveries') {
    const from = q.get('filter[started_at][gte]'), types = q.get('filter[event_type]')?.split(',')
    return page(api.deliveries.filter((d) => !api.noLogs && (!from || d.started_at >= from) && (!types || types.includes(d.webhook.event_type))), q)
  }
  return err('10005', 'Resource not found', 'The requested resource or URL could not be found.', 404)
}

let server
function listen() {
  server = https.createServer({ cert: readFileSync(cert), key: readFileSync(key) }, (req, res) => {
    const c = []
    req.on('data', (d) => c.push(d)).on('end', async () => {
      if (req.headers.host?.startsWith('media.')) {
        const f = api.files.get(`https://media.telnyx.test${req.url}`)
        res.writeHead(f ? 200 : 404, { 'content-type': f?.type || 'text/plain' })
        return res.end(f?.data || 'not found')
      }
      const raw = Buffer.concat(c).toString()
      const t = req.method === 'POST' && api.trouble
      if (t) {
        out({ event: 'Trouble', kind: t.kind })
        if (--t.times <= 0) api.trouble = null
        if (t.kind === 'cut-before') return req.socket.destroy() // never handled
        if (t.kind === '503') return reply(res, err('10016', 'Service Unavailable', 'Please try again later.', 503))
        if (t.kind === '429') return reply(res, { ...err('10011', 'Too many requests', 'You have exceeded the maximum number of allowed requests.', 429), headers: { 'retry-after': '1' } })
        if (t.kind === 'money') return reply(res, err('40333', 'Spend limit reached', 'The daily spend limit of this messaging profile was reached.', 429))
        if (t.kind === 'cut-after') { // accepted, and then nobody hears of it: the way to a doubled text
          await route(req, raw)
          return req.socket.destroy()
        }
      }
      try {
        reply(res, await route(req, raw))
      } catch (e) {
        reply(res, err('10007', 'Unexpected error', e.message, 500))
      }
    })
  })
  server.on('tlsClientError', () => {})
  return new Promise((r, j) => server.on('error', j).listen(443, '0.0.0.0', r))
}
// Everything said, for shapes.py to read with Telnyx's own client.
const wire = (x) => appendFileSync(cfg.dir + '/wire.jsonl', JSON.stringify(x) + '\n')
const reply = (res, { status, body, headers }) => {
  wire({ asked: `${res.req.method} ${res.req.url.replace(/\?.*/, '')}`, status, body })
  res.writeHead(status, { 'content-type': 'application/json', 'x-request-id': randomUUID(), ...headers })
  res.end(JSON.stringify(body))
}

// ---------------------------------------------------------------------------
// What the rig may ask for

/** Where the household can be rung: the addresses it signed in from. */
async function contacts() {
  const l = (listed = [])
  const whole = new Promise((r) => (l.done = r))
  await ami.act({ Action: 'PJSIPShowContacts' })
  await Promise.race([whole, sleep(300)]) // without contacts there is no list
  listed = null
  return l.map((c) => c.Uri)
}

const ops = {
  start: async (o) => (await listen(), o.asterisk !== false && (await startAsterisk(o.conf), cfg.trace && (await command('pjsip set logger on'))), { publicKey: publicKey.export({ type: 'spki', format: 'der' }).subarray(-32).toString('base64') }),
  hook: ({ url }) => void (api.hook = url),
  trouble: ({ kind, times = 1 }) => void (api.trouble = { kind, times }),
  logs: ({ on }) => void (api.noLogs = !on),
  incoming,
  fate: ({ to, like }) => void api.fates.set(to, like),
  posts: () => api.posts,
  message: ({ id }) => api.messages.get(id),
  apiDown: () => new Promise((r) => (server.close(r), server.closeAllConnections())),
  apiUp: listen,
  asteriskDown: ({ sig }) => stopAsterisk(sig),
  asteriskUp: ({ conf }) => startAsterisk(conf),
  command: ({ c }) => command(c),
  contacts,
  channels: async () => (await command('core show channels concise')).split('\n').filter((l) => l.startsWith('PJSIP/')),
  /** Rings the household. */
  ring: async ({ from, name = '', hide, tag, secs = 60, say = 'person', then = 'loop', to = 'number', wait = 0 }) => {
    const contact = (await contacts())[0]
    if (!contact) return { registered: false }
    const uri = to === 'number' ? contact.replace(/^(sips?:)[^@]*@/, `$1${number}@`) : contact
    const r = await ami.act({ Action: 'Originate', Channel: 'Local/s@ring-home/n', Context: 'ring-home', Exten: 'talk', Priority: '1', Async: 'true', Timeout: String(secs * 1000 + 5000), CallerID: `"${name}" <${from}>`,
      Variable: [`__NUM=${from}`, `__NAME=${name}`, `__HIDE=${hide ? 'yes' : ''}`, `__TAG=${tag}`, `__SECS=${secs}`, `__SAY=${say}`, `__THEN=${then}`, `__BEFORE=${wait}`, `__DEST=PJSIP/homebirdtest/${uri}`] })
    return { registered: true, response: r.Response, uri }
  },
  hangup: async ({ channel }) => (await ami.act({ Action: 'Hangup', Channel: channel, Cause: '16' })).Response,
  dtmf: async ({ channel, digit }) => (await ami.act({ Action: 'PlayDTMF', Channel: channel, Digit: digit, Duration: '120' })).Response,
  quit: async () => (await stopAsterisk(), server.close(), setTimeout(() => process.exit(0), 50), null),
}
createInterface({ input: process.stdin }).on('line', async (l) => {
  const { id, op, ...arg } = JSON.parse(l)
  try {
    out({ id, ok: (await ops[op](arg)) ?? null })
  } catch (e) {
    out({ id, error: e.message })
  }
}).on('close', () => ops.quit())
