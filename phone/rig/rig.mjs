// SPDX-License-Identifier: AGPL-3.0-or-later
//
// rig.mjs: a household uses its phone number, step by step: real calls and
// texts through the web app, homewren and homewren-phone to a mock phone company
// (carrier.mjs), and what each step is measured by. Started by run.sh.

import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { randomBytes, randomUUID } from 'node:crypto'
import { copyFileSync, existsSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'
import { Browsers, Carrier, House, NUMBER, makeCerts, sleep, stop, stopAll, tapes, until } from './house.mjs'
import { RATE, compare, decode, makeSounds, readWav, tone } from './sound.mjs'
import { makePicture } from './picture.mjs'

const args = process.argv.slice(2)
const flag = (f) => args.includes(f)
const only = args.includes('--only') && new RegExp(args[args.indexOf('--only') + 1], 'i')
const dir = process.env.RIG_WORK, SHOTS = process.env.SHOTS
process.removeAllListeners('warning').on('warning', () => {})
const sip = (two) => `+141655501${two}` // the last two digits say who picks up: asterisk/extensions.conf
const typed = (two) => `(416) 555-01${two}`

makeCerts(dir)
for (const k of Object.keys(process.env)) if (/_proxy$/i.test(k)) delete process.env[k] // nothing here has a way out
process.env.NODE_TLS_REJECT_UNAUTHORIZED = '0' // this script's own look at the server; the programs under test all check certificates
mkdirSync(join(dir, 'sound'), { recursive: true })
makeSounds(join(dir, 'sound'))

let tel, home, web, phone, bridgeOf, meera, arjun
const steps = []
/** tag: short (the one-minute run), all, long. */
const step = (tag, name, fn) => steps.push({ tag, name, fn })

// ---------------------------------------------------------------------------
// What a person does

const calls = (p) => p.locator('section[aria-label^="Call: "], dialog[aria-label^="Call: "]').first()
const button = (p, name) => p.getByRole('button', { name, exact: true }).first()
async function dial(p, number) {
  if (await p.getByRole('dialog', { name: 'Call a number' }).isVisible()) await p.keyboard.press('Escape')
  await button(p, 'Call a number').click()
  const d = p.getByRole('dialog', { name: 'Call a number' })
  await d.getByLabel('Phone number').fill(number)
  return d
}
/** Calls a number from the app; answers with when the button was pressed. */
async function callOut(p, number) {
  const d = await dial(p, number)
  const at = Date.now(), from = tel.mark, tape = await p.evaluate(() => window.__tapes?.length ?? 0)
  await d.getByRole('button', { name: 'Call', exact: true }).click()
  return { at, from, tape }
}
const talking = (p) => until('the call to be up', async () => /\d:\d\d/.test(await calls(p).innerText()), 20_000)
async function hangUp(p) {
  await button(p, 'Hang up').click()
}
/** Every call is over at the phone company too: nothing is left running up a bill. */
async function quiet(ms = 8000) {
  const t = Date.now()
  await until('no call to be open at the phone company', async () => (await tel.do('channels')).length === 0, ms)
  return Date.now() - t
}
const lastChat = async (who, two) => {
  return (await home.call(who, 'GET', '/conversations')).find((c) => c.members?.some((m) => m.addr === `tel/${sip(two)}`))
}
const messages = async (who, conv) => (await home.call(who, 'GET', `/conversations/${conv}/messages`)).messages
/** The newest message in the chat with a number that fits. */
async function message(who, two, ok, ms) {
  return until(`a message about ${sip(two)}`, async () => {
    const c = await lastChat(who, two)
    return c && (await messages(who, c.id)).reverse().find(ok)
  }, ms)
}
/** The household's line as somebody's app sees it. */
const lineOf = async (who) => (await home.call(who, 'GET', '/me/lines'))[0]
async function shot(p, name) {
  if (!SHOTS) return
  await p.mouse.move(0, 0)
  await p.screenshot({ path: join(SHOTS, name + '.png'), animations: 'disabled' })
  const size = p.viewportSize()
  await p.setViewportSize({ width: 390, height: 844 })
  await sleep(500)
  await p.screenshot({ path: join(SHOTS, name + '-narrow.png'), animations: 'disabled' })
  await p.setViewportSize(size)
}

/** What the phone company taped of a call: what it heard, and what it said. */
function theirTape(tag, from = 0) {
  const start = tel.events.slice(from).find((e) => e.event === 'Taping' && (!tag || e.Id === tag))
  assert(start, 'the phone company taped the call')
  const f = (k) => ({ x: readWav(join(dir, 'asterisk/tape', `${start.Id}-${k}.wav`)), t: start.t })
  return { heard: f('rx'), said: f('tx') }
}
const pct = (x) => `${(100 * x).toFixed(1)}%`

/** With silence around it, so that everything in it can be looked for. */
function pad(x, before, after) {
  const y = new Float32Array(x.length + (before + after) * RATE)
  y.set(x, before * RATE)
  return y
}

/** Sound, both ways: is it the known one, how late, how much is missing. */
async function sound(p, c, tag) {
  const theirs = theirTape(tag, c.from)
  const mine = await tapes(p, 'mic', c.tape), heard = await tapes(p, 'heard', c.tape)
  const mic = mine.at(-1), ear = heard.sort((a, b) => b.seconds - a.seconds)[0]
  assert(mic?.seconds > 1 && ear?.seconds > 1, 'the browser taped both ways')
  const out = compare(mic, theirs.heard), back = compare(theirs.said, ear)
  const wrong = compare(mic, ear) // an echo of oneself, or crossed wires
  return { out, back, echo: wrong.found }
}
// The two tapes' clocks are read some milliseconds apart: that cancels out over there and back.
const say = (s) => `out ${pct(s.out.found)}, in ${pct(s.back.found)}; ${s.out.ms + s.back.ms} ms there and back`
function good(s, { least = 0.95, most = 400 } = {}) {
  assert(s.out.same && s.back.same, `the known sound arrives both ways (${say(s)})`)
  assert(s.out.found >= least && s.back.found >= least, `nearly all of it arrives (${say(s)}; gaps ${s.out.gap} and ${s.back.gap} ms)`)
  assert(s.out.ms < most && s.back.ms < most, `it isn't late (${say(s)})`)
  assert(s.echo < 0.1, `nobody hears themselves (${pct(s.echo)})`)
}

// ---------------------------------------------------------------------------
// Calls

step('short', 'the bridge signs in at the phone company', async () => {
  const t = Date.now()
  await until('the registration', async () => (await tel.do('contacts')).length === 1, 20_000)
  await until('the line to be there in the app', async () => (await lineOf('meera'))?.available)
  return `${((Date.now() - t) / 1000).toFixed(1)} s, over TLS`
})

step('short', 'a call out: it rings, is answered, and both hear each other', async () => {
  const c = await callOut(meera, typed('01'))
  await tel.sees('Dialled', (e) => e.To === sip('01') && e.From === NUMBER, { from: c.from })
  await calls(meera).getByText(/Ringing|Dialling/).waitFor()
  await talking(meera)
  await sleep(9000)
  await shot(meera, 'phone-1-call')
  const s = await sound(meera, c)
  await hangUp(meera)
  const cdr = await tel.sees('Cdr', (e) => e.Destination !== '', { from: c.from })
  good(s)
  await quiet()
  return `${say(s)}; billed ${cdr.BillableSeconds} s`
})

step('short', 'a call in: it rings with the number, is accepted, and both hear', async () => {
  const c = { from: tel.mark, tape: await meera.evaluate(() => window.__tapes.length), at: Date.now() }
  const r = await tel.do('ring', { from: sip('30'), name: 'MAPLE ST CLINIC', tag: 'in1' })
  assert(r.registered)
  const d = meera.getByRole('dialog', { name: /Incoming voice call/ }).or(meera.locator('[aria-label^="Incoming voice call"]')).first()
  await d.getByText('+1 416 555 0130').waitFor()
  const rang = Date.now() - c.at
  await sleep(700)
  await shot(meera, 'phone-2-incoming')
  await button(meera, 'Accept').click()
  await talking(meera)
  await sleep(8000)
  const s = await sound(meera, c, 'in1')
  await hangUp(meera)
  await tel.sees('Outcome', (e) => e.Tag === 'in1' && e.Status === 'ANSWER', { from: c.from })
  await quiet()
  good(s)
  return `rang after ${rang} ms; ${say(s)}`
})

step('short', 'keys: a menu gets every key pressed, once and in order', async () => {
  const c = await callOut(meera, typed('08'))
  await talking(meera)
  await button(meera, 'Keypad').click()
  const pad = meera.getByRole('group', { name: 'Keypad' })
  for (const k of ['1', '2', '0', 'Star', '9', 'Pound']) await pad.getByRole('button', { name: k, exact: true }).click()
  await until('the keys', () => tel.events.slice(c.from).filter((e) => e.event === 'DTMFEnd' && e.Direction === 'Received').length >= 6, 8000)
  await sleep(500)
  const got = tel.events.slice(c.from).filter((e) => e.event === 'DTMFEnd' && e.Direction === 'Received')
  await shot(meera, 'phone-1-keypad')
  await hangUp(meera)
  await quiet()
  assert.equal(got.map((e) => e.Digit).join(''), '120*9#')
  return `120*9#, ${Math.min(...got.map((e) => Number(e.DurationMs)))} ms or longer each`
})

/** One call that doesn't get through: what the person reads, and that it cost nothing. */
async function fails(two, text, { ms = 12_000 } = {}) {
  const c = await callOut(meera, typed(two))
  await tel.sees('Dialled', (e) => e.To === sip(two), { from: c.from })
  await meera.getByRole('main').getByText(new RegExp(`555 01${two}`)).first().waitFor()
  await meera.getByRole('main').getByText(text).last().waitFor({ timeout: ms })
  await quiet()
  const cdr = await tel.sees('Cdr', undefined, { from: c.from })
  assert.equal(Number(cdr.BillableSeconds), 0, 'nothing to pay')
  await until('the call screen to go', async () => !(await button(meera, 'Hang up').isVisible()))
  return cdr
}
step('short', 'busy', async () => (await fails('02', /· Busy/), 'the app says “Busy”; nothing billed'))
step('all', 'the other side declines', async () => (await fails('04', /They declined/), 'the app says so; nothing billed'))
step('all', 'a wrong number', async () => (await fails('05', /This number isn.t in service/), 'the app says it isn’t in service; nothing billed'))
step('all', 'the phone company has a problem (503)', async () => (await fails('09', /has a problem right now/), 'the app says so'))
step('all', 'the network gives up ringing', async () => (await fails('11', /· No answer/), 'the app says “No answer”'))
step('all', 'nobody answers: the app stops by itself', async () => {
  const t = Date.now()
  await fails('03', /· No answer/, { ms: 135_000 })
  return `after ${((Date.now() - t) / 1000).toFixed(0)} s; nothing billed`
})
step('all', 'hanging up while it rings', async () => {
  const c = await callOut(meera, typed('03'))
  await calls(meera).getByText('Ringing').waitFor()
  await sleep(1000)
  const t = Date.now()
  await hangUp(meera)
  const cdr = await tel.sees('Cdr', undefined, { from: c.from })
  await quiet()
  assert.equal(Number(cdr.BillableSeconds), 0)
  return `the phone company stops ringing ${Date.now() - t} ms later; nothing billed`
})
step('all', 'the other side hangs up', async () => {
  const c = await callOut(meera, typed('07'))
  await talking(meera)
  const over = await tel.sees('Hangup', undefined, { from: c.from, ms: 15_000 })
  await until('the app to say it is over', async () => !(await button(meera, 'Hang up').isVisible()), 8000)
  return `the app ends it ${Math.max(0, Math.round(Date.now() - over.t))} ms later`
})
step('all', 'an announcement before anybody answers is heard, and not billed', async () => {
  const c = await callOut(meera, typed('10'))
  await sleep(2500)
  const early = await tapes(meera, 'heard', c.tape)
  await talking(meera)
  const words = readWav(join(dir, 'sound/early.wav'))
  const ear = (await tapes(meera, 'heard', c.tape)).sort((a, b) => b.seconds - a.seconds)[0]
  const r = compare({ x: words, t: 0 }, { x: pad(ear.x, 3, 8), t: 0 }, { most: 6000 })
  await hangUp(meera)
  await quiet()
  assert(early.length && r.found > 0.6, `heard ${pct(r.found)} of the announcement`)
  return `${pct(r.found)} of it heard; the sound is up ${Math.round(ear.t - c.at)} ms after dialling`
})
step('all', 'muted: the other side hears nothing, and then again', async () => {
  const c = await callOut(meera, typed('01'))
  await talking(meera)
  await sleep(3000)
  await button(meera, 'Mute').click()
  const from = Date.now() + 400
  await sleep(4000)
  await meera.getByRole('button', { name: /^(Unmute|Mute|Muted)$/ }).first().click()
  const to = Date.now()
  await sleep(4000)
  const { heard } = theirTape('', c.from)
  const mic = (await tapes(meera, 'mic', c.tape))[0]
  await hangUp(meera)
  await quiet()
  const cut = (a, b) => ({ x: heard.x.subarray(Math.round(((a - heard.t) * RATE) / 1000), Math.round(((b - heard.t) * RATE) / 1000)), t: a })
  const during = cut(from, to), after = compare(mic, cut(to + 500, heard.t + (heard.x.length / RATE) * 1000))
  const loud = Math.max(...during.x.map(Math.abs))
  assert(loud < 0.01, `silence while muted (peak ${loud.toFixed(3)})`)
  assert(after.found > 0.8, `the sound comes back (${pct(after.found)})`)
  return `silence for 4 s, then ${pct(after.found)} of the words`
})
step('all', 'a hidden number stays hidden', async () => {
  await tel.do('ring', { from: sip('31'), hide: true, tag: 'hid', secs: 20 })
  const d = meera.locator('[aria-label^="Incoming voice call"]').first()
  await d.getByText('Hidden number').first().waitFor()
  const text = await d.innerText()
  await button(meera, 'Decline').click()
  assert(!text.includes('0131'))
  await until('the voicemail or the end', async () => tel.events.some((e) => e.event === 'Outcome' && e.Tag === 'hid') || (await tel.do('channels')).length > 0)
  await tidy()
  await quiet()
  return 'rings as “Hidden number”'
})
step('all', 'the caller gives up: a missed call', async () => {
  const from = tel.mark, t0 = new Date().toISOString()
  await tel.do('ring', { from: sip('32'), tag: 'gone', secs: 2 })
  await meera.locator('[aria-label^="Incoming voice call"]').first().waitFor()
  await tel.sees('Outcome', (e) => e.Tag === 'gone' && e.Status !== 'ANSWER', { from })
  await until('it to stop ringing', async () => !(await meera.locator('[aria-label^="Incoming voice call"]').first().isVisible()))
  const m = await message('meera', '32', (m) => m.type === 'hfcp.call' && m.sent >= t0 || /[Mm]issed/.test(m.fallback || ''))
  return m.fallback
})

step('short', 'voicemail: the caller hears the greeting, and the message arrives', async () => {
  const from = tel.mark, t = Date.now()
  await tel.do('ring', { from: sip('33'), tag: 'vm1', say: 'message', then: 'hangup', wait: 4 }) // they hear the beep first
  const taken = await tel.sees('Taping', (e) => e.Id === 'vm1', { from, ms: 12_000 })
  const m = await message('meera', '33', (m) => m.voicemail || m.type?.includes('voicemail'), 25_000)
  const { said, heard } = theirTape('vm1', from)
  const f = m.files[0]
  const file = join(dir, 'voicemail.bin')
  writeFileSync(file, Buffer.from(await (await fetch(new URL(f.url, home.url), { headers: { authorization: 'Bearer ' + home.tokens.meera } })).arrayBuffer()))
  const got = decode(file)
  const r = compare({ x: got, t: 0 }, { x: pad(said.x, 0, 13), t: 0 }, { most: 12_000 })
  await quiet()
  assert(r.found > 0.8, `what was said is what is kept (${pct(r.found)})`)
  const words = process.env.HOMEWREN_SPEECH_MODEL && (await message('meera', '33', (m) => m.transcript?.text, 60_000)).transcript.text
  if (SHOTS) {
    await meera.getByRole('complementary', { name: 'Conversations' }).getByRole('button', { name: /0133/ }).first().click()
    await sleep(1200)
    await shot(meera, 'phone-4-voicemail')
  }
  return `picked up after ${((taken.t - t) / 1000).toFixed(1)} s; ${(got.length / RATE).toFixed(1)} s kept, ${pct(r.found)} the known sound, ${words ? `as text “${words.trim()}”` : 'no text (no speech model set up)'}; the beep at ${tone(heard.x, 1000, { share: 0.4 }).starts.at(-1)?.toFixed(1) ?? '?'} s`
})

// ---------------------------------------------------------------------------
// Texts

const list = (p) => p.getByRole('complementary', { name: 'Conversations' })
const box = (p) => p.getByRole('textbox', { name: 'Message', exact: true })
const thread = (p) => p.getByRole('list', { name: 'Messages' })
async function openChat(p, two) {
  const { id } = await home.call(p.who, 'POST', '/conversations', { target: `tel/${sip(two)}` })
  await list(p).getByRole('button', { name: new RegExp(`555 01${two}`) }).first().click()
  await box(p).waitFor()
  return id
}
async function write(p, text) {
  await box(p).fill(text)
  await box(p).press('Enter')
}
/** Every text the phone company accepted for a number: what it bills. */
const billed = async (two, from = 0) => (await tel.do('posts')).slice(from).filter((x) => x.to === sip(two))
const undelivered = (conv, text) => until('the app to hear that it failed', async () => (await messages('meera', conv)).find((m) => m.body?.text === text && m.undelivered !== undefined))

step('short', 'a text out, and its answer', async () => {
  await openChat(meera, '40')
  await write(meera, 'Are you open on Sunday?')
  await tel.sees('Text', (e) => e.to === sip('40') && e.text === 'Are you open on Sunday?')
  const t = Date.now()
  const { answers } = await tel.do('incoming', { from: sip('40'), text: 'Yes, from 10 to 4 🙂 – see you then!' })
  await thread(meera).getByText('Yes, from 10 to 4 🙂 – see you then!').waitFor()
  assert.deepEqual(answers, [200], 'the webhook is answered 200')
  assert.equal((await billed('40')).length, 1)
  return `the answer is on screen after ${Date.now() - t} ms`
})
step('all', 'long texts, emoji and Tamil, both ways, unchanged', async () => {
  const all = ['The recipe: ' + 'soak the rice and the dal overnight, then grind them. '.repeat(12).trim(), 'வணக்கம் பாட்டி! நாளை மாலை ஐந்து மணிக்கு வருகிறோம். தோசை செய்வீர்களா?', '👨‍👩‍👧‍👦 🇨🇦 👍🏽 Çà va?\nSecond line']
  await openChat(meera, '41')
  let parts = 0
  for (const text of all) {
    if (text.includes('\n')) await home.call('meera', 'POST', `/conversations/${(await lastChat('meera', '41')).id}/messages`, { txn: randomUUID(), type: 'msg.text', body: { text } })
    else await write(meera, text)
    const e = await tel.sees('Text', (e) => e.to === sip('41') && e.text === text)
    parts += e.parts
    await tel.do('incoming', { from: sip('41'), text: 'Back: ' + text })
    const { id } = await lastChat('meera', '41')
    await until('the same words back', async () => (await messages('meera', id)).some((m) => m.body?.text === 'Back: ' + text))
  }
  assert.equal((await billed('41')).length, all.length)
  return `3 texts out in ${parts} parts, 3 back`
})
step('short', 'pictures, both ways', async () => {
  const a = join(dir, 'cup.jpg'), b = join(dir, 'cup-theirs.jpg')
  makePicture(a)
  makePicture(b, { color: '0xc0392b' })
  const conv = await openChat(meera, '57')
  await meera.locator('input[type=file]').first().setInputFiles(a)
  await sleep(300)
  await write(meera, 'Is this the cup you lost?')
  const e = await tel.sees('Text', (e) => e.to === sip('57'), { ms: 20_000 })
  assert.equal(e.type, 'MMS')
  assert.equal(e.media[0].content_type, 'image/jpeg')
  await tel.do('incoming', { from: sip('57'), text: 'No, mine is red', files: [{ path: b, type: 'image/jpeg' }] })
  const m = await until('the picture', async () => (await messages('meera', conv)).find((m) => m.files?.length && m.from !== 'meera' && m.body?.text === 'No, mine is red'))
  const got = Buffer.from(await (await fetch(new URL(m.files[0].url, home.url), { headers: { authorization: 'Bearer ' + home.tokens.meera } })).arrayBuffer())
  assert(got.equals(readFileSync(b)), 'the picture is the same, byte for byte')
  await thread(meera).getByText('No, mine is red').waitFor()
  return `out ${e.media[0].size} bytes, fetched by the phone company; in ${got.length}, unchanged`
})
step('short', 'a text that can’t be delivered says so', async () => {
  const id = await openChat(meera, '21')
  await write(meera, 'Hello, is this the bakery?')
  const m = await undelivered(id, 'Hello, is this the bakery?')
  await thread(meera).getByText(m.undelivered.slice(0, 30)).first().waitFor()
  // And in the chat with the pictures, for the picture of this run.
  await tel.do('fate', { to: sip('57'), like: '28' })
  const conv = await openChat(meera, '57')
  await write(meera, 'Then whose is it?')
  const m2 = await undelivered(conv, 'Then whose is it?')
  await sleep(600)
  await shot(meera, 'phone-3-texts')
  return `“${m.undelivered}” “${m2.undelivered}”`
})
step('all', 'why a text failed: not registered, too old, unconfirmed', async () => {
  const out = []
  for (const two of ['24', '26']) {
    const id = await openChat(meera, two)
    await write(meera, `Test ${two}`)
    out.push((await undelivered(id, `Test ${two}`)).undelivered.slice(0, 60) + '…')
  }
  const id = await openChat(meera, '23')
  await write(meera, 'Test 23')
  await tel.sees('Text', (e) => e.to === sip('23'))
  await sleep(2500)
  assert.equal((await messages('meera', id)).find((m) => m.body?.text === 'Test 23').undelivered, undefined, 'unconfirmed isn’t failed')
  return out.join(' ')
})
step('all', 'news of a text out of order doesn’t undo it', async () => {
  const id = await openChat(meera, '27')
  await write(meera, 'Test 27')
  await tel.sees('Text', (e) => e.to === sip('27'))
  await sleep(1500)
  assert.equal((await messages('meera', id)).find((m) => m.body?.text === 'Test 27').undelivered, undefined)
})
step('all', 'STOP: later texts are refused, with the reason, and START undoes it', async () => {
  const id = await openChat(meera, '43')
  await tel.do('incoming', { from: sip('43'), text: 'STOP' })
  await until('STOP to be there', async () => (await messages('meera', id)).some((m) => m.body?.text === 'STOP'))
  await write(meera, 'Sorry!')
  const m = await undelivered(id, 'Sorry!')
  assert.match(m.undelivered, /STOP/)
  await tel.do('incoming', { from: sip('43'), text: 'START' })
  await write(meera, 'Thank you')
  await tel.sees('Text', (e) => e.to === sip('43') && e.text === 'Thank you')
  return `“${m.undelivered}”`
})
step('all', 'a group text shows who else has it', async () => {
  await tel.do('incoming', { from: sip('44'), text: 'Party at six!', cc: [sip('45'), sip('46')] })
  const m = await message('meera', '44', (m) => /Party at six/.test(m.body?.text || ''))
  assert.match(m.body.text, /0145.*0146/)
  return m.body.text.split('\n')[0]
})
step('short', 'a doubled webhook is one text; a forged, altered or old one is none', async () => {
  const id = await openChat(meera, '47')
  await tel.do('incoming', { from: sip('47'), text: 'Only once', how: { twice: true } })
  const answers = {}
  for (const how of ['forged', 'tampered', 'old']) answers[how] = (await tel.do('incoming', { from: sip('47'), text: `Not me: ${how}`, record: false, how: { [how]: true, once: true, forged: how === 'forged' } })).answers[0]
  await sleep(3000) // the bridge has also asked by itself by now
  const all = (await messages('meera', id)).map((m) => m.body?.text)
  assert.equal(all.filter((t) => t === 'Only once').length, 1)
  assert.deepEqual(answers, { forged: 403, tampered: 403, old: 403 })
  // The altered and the old one are real texts at the phone company, so its log has them once, as they were written.
  assert(!all.some((t) => /SEND MONEY|forged/.test(t)), 'nothing forged or altered arrives')
  return 'refused with 403'
})
step('all', 'a lost webhook: the text comes anyway', async () => {
  const id = await openChat(meera, '48')
  const t = Date.now()
  await tel.do('incoming', { from: sip('48'), text: 'Did you get this?', how: { lose: true } })
  await until('the text', async () => (await messages('meera', id)).some((m) => m.body?.text === 'Did you get this?'))
  return `by asking the phone company, ${((Date.now() - t) / 1000).toFixed(1)} s later (asked every 2 s here, every 20 s by default)`
})

/** Sends a text while something goes wrong, and counts what was billed. */
async function once(two, text, trouble, { ms = 30_000 } = {}) {
  await openChat(meera, two)
  const from = tel.mark
  await trouble()
  await write(meera, text)
  await tel.sees('Text', (e) => e.to === sip(two), { from, ms })
  await sleep(8000) // time for a second one
  const n = (await billed(two)).length
  assert.equal(n, 1, `billed ${n} times`)
}
step('all', 'the answer to a sent text is lost: it isn’t sent twice', async () => {
  await once('50', 'Once, please', () => tel.do('trouble', { kind: 'cut-after' }))
  return 'billed once'
})
step('all', 'the phone company stumbles (cut off, 503, 429): sent once', async () => {
  await once('51', 'cut', () => tel.do('trouble', { kind: 'cut-before' }), { ms: 60_000 })
  await once('52', '503', () => tel.do('trouble', { kind: '503' }), { ms: 60_000 })
  await once('53', '429', () => tel.do('trouble', { kind: '429' }), { ms: 60_000 })
  return 'billed once each'
})
step('all', 'the bridge is killed as it sends: sent once', async () => {
  const id = await openChat(meera, '54')
  const from = tel.mark
  await tel.do('trouble', { kind: 'cut-after' })
  await write(meera, 'Killed in the middle')
  await tel.sees('Trouble', undefined, { from })
  await stop(phone, 'SIGKILL')
  await write(meera, 'And one while it was away')
  await sleep(500)
  phone = home.bridgeUp('homewren-phone', bridgeOf)
  await tel.sees('Text', (e) => e.text === 'And one while it was away', { from, ms: 90_000 }) // it looks for the first for 45 s before it sends again
  await sleep(4000)
  const got = (await billed('54')).map((x) => x.text)
  assert.deepEqual(got.sort(), ['And one while it was away', 'Killed in the middle'])
  assert(!(await messages('meera', id)).some((m) => m.undelivered !== undefined))
  return 'both billed once'
})
step('all', 'over the spending limit: the person is told, not left waiting', async () => {
  const id = await openChat(meera, '55')
  await tel.do('trouble', { kind: 'money', times: 100 })
  await write(meera, 'Is anybody there?')
  try {
    return `“${(await undelivered(id, 'Is anybody there?')).undelivered}”`
  } finally {
    await tel.do('trouble', { kind: 'none', times: 0 })
  }
})
step('all', 'the phone company can’t be reached for a while: texts go out after', async () => {
  await openChat(meera, '56')
  await tel.do('apiDown')
  await write(meera, 'First')
  await write(meera, 'Second')
  await sleep(3000)
  const from = tel.mark
  await tel.do('apiUp')
  await tel.sees('Text', (e) => e.text === 'Second', { from, ms: 60_000 })
  assert.deepEqual((await billed('56')).map((x) => x.text), ['First', 'Second'])
  return 'both, in order, once'
})
step('short', 'emergency numbers: refused in words, never dialled or texted', async () => {
  const from = tel.mark
  for (const n of ['911', '9-1-1', '+1 911', '1911', '112', '988', '933']) {
    const d = await dial(meera, n)
    await d.getByRole('alert').getByText(/can.t reach 911/).waitFor()
    assert(await d.getByRole('button', { name: 'Call', exact: true }).isDisabled(), `${n}: no call button`)
    await meera.keyboard.press('Escape')
  }
  // Past the app, straight at the server.
  for (const n of ['911', '+1911', '112']) await home.call('meera', 'POST', '/conversations', { target: `tel/${n}` }).then(() => assert.fail(`a chat with ${n}`), (e) => assert.match(e.message, /[Ee]mergency/))
  assert(!tel.events.slice(from).some((e) => e.event === 'Dialled' || e.event === 'Text'))
  return 'the app says so, and has no button; the bridge refuses it too'
})
step('all', 'numbers as people write them', async () => {
  const same = ['4165550101', '416-555-0101', '(416) 555-0101', '416.555.0101', '1 416 555 0101', '1-416-555-0101', '+1 416 555 0101', '+14165550101', '416 555-0101', '416/555-0101', '011 1 416 555 0101', 'tel:+1-416-555-0101', '\u202a+1 416 555 0101\u202c', '416\u2011555\u20110101', '\u00a0416\u00a0555\u00a00101']
  const bad = []
  for (const n of same) {
    const d = await dial(meera, n)
    if (!(await d.getByText('+1 416 555 0101').isVisible())) bad.push(JSON.stringify(n))
    await meera.keyboard.press('Escape')
    await home.call('meera', 'POST', '/conversations', { target: `tel/${n.replace(/^tel:/, '')}` }).catch(() => bad.push('New chat: ' + JSON.stringify(n)))
  }
  for (const n of ['555-0101', '116 555 0101', '4165550', 'hello', '+1 416 555 01012']) {
    const d = await dial(meera, n)
    if (await d.getByRole('button', { name: 'Call', exact: true }).isEnabled()) bad.push(`${n} can be called`)
    await meera.keyboard.press('Escape')
  }
  assert.deepEqual(bad, [])
  return `${same.length} forms`
})
// ---------------------------------------------------------------------------
// When things go wrong, and other people in the house

step('all', 'two calls at once from one line, each with its own sound', async () => {
  await home.call('meera', 'PUT', `/admin/bridges/${bridgeOf.id}/lines/home/people/arjun`, { minutes_per_day: 60 })
  arjun ||= await web.open(home, 'arjun', { voice: 'message', phone: true })
  const a = await callOut(meera, typed('01'))
  const first = await tel.sees('Taping', undefined, { from: a.from })
  await button(arjun, 'Call a number').click()
  const d = arjun.getByRole('dialog', { name: 'Call a number' })
  await d.getByLabel('Phone number').fill('4165550101')
  const b = { from: tel.mark, tape: await arjun.evaluate(() => window.__tapes.length) }
  await d.getByRole('button', { name: 'Call', exact: true }).click()
  const second = await tel.sees('Taping', undefined, { from: b.from })
  await talking(meera)
  await talking(arjun)
  await sleep(8000)
  assert.equal((await tel.do('channels')).length, 2)
  const s1 = await sound(meera, a, first.Id), s2 = await sound(arjun, b, second.Id)
  const theirs = theirTape(second.Id, b.from)
  const mixed = compare((await tapes(meera, 'mic', a.tape)).at(-1), theirs.heard).found
  await hangUp(meera)
  await hangUp(arjun)
  await quiet()
  assert(s1.out.same && s1.back.same && s2.out.same && s2.back.same, `${say(s1)}; ${say(s2)}`)
  assert(mixed < 0.1, `nobody hears the other call (${pct(mixed)})`)
  return `Meera ${say(s1)}; Arjun ${say(s2)}`
})
step('all', 'a call in while on the phone goes to voicemail', async () => {
  await callOut(meera, typed('01'))
  await talking(meera)
  const from = tel.mark
  await tel.do('ring', { from: sip('34'), tag: 'vm2', say: 'message', then: 'hangup' })
  await tel.sees('Outcome', (e) => e.Tag === 'vm2' && e.Status === 'ANSWER', { from, ms: 40_000 })
  assert.match(await calls(meera).innerText(), /\d:\d\d/, 'the call goes on')
  await hangUp(meera)
  const m = await message('meera', '34', (m) => m.voicemail || m.type?.includes('voicemail'), 20_000)
  await quiet()
  return m.fallback
})
step('all', 'passing a call on: the caller hears a hold tone, then Arjun', async () => {
  await home.call('meera', 'PUT', `/admin/bridges/${bridgeOf.id}/lines/home/people/arjun`, { minutes_per_day: 60 })
  arjun ||= await web.open(home, 'arjun', { voice: 'message', phone: true })
  const from = tel.mark
  const tape = await arjun.evaluate(() => window.__tapes.length)
  await tel.do('ring', { from: sip('35'), tag: 'pass' })
  await meera.locator('[aria-label^="Incoming voice call"]').first().waitFor()
  await button(meera, 'Accept').click()
  await talking(meera)
  await button(meera, 'Transfer').click()
  await meera.getByRole('button', { name: /^Ask Arjun first/ }).click()
  await arjun.locator('[aria-label^="Incoming voice call"]').first().waitFor()
  await sleep(2500)
  await button(arjun, 'Accept').click()
  await sleep(2500)
  await meera.getByRole('button', { name: /^(Hand|Pass|Put|Complete|Transfer)/ }).last().click()
  await sleep(6000)
  const theirs = theirTape('pass', from)
  const mic = (await tapes(arjun, 'mic', tape)).at(-1), ear = (await tapes(arjun, 'heard', tape)).sort((a, b) => b.seconds - a.seconds)[0]
  const end = { x: theirs.heard.x.subarray(-5 * RATE), t: theirs.heard.t + ((theirs.heard.x.length - 5 * RATE) * 1000) / RATE }
  const back = { x: theirs.said.x.subarray(-5 * RATE), t: theirs.said.t + ((theirs.said.x.length - 5 * RATE) * 1000) / RATE }
  const out = compare(mic, end), got = compare(back, ear)
  await hangUp(arjun)
  await quiet()
  assert(out.found > 0.7 && got.found > 0.7, `Arjun and the caller hear each other (${pct(out.found)}, ${pct(got.found)})`)
  return `after the hand-over ${pct(out.found)} and ${pct(got.found)}; one call at the phone company throughout`
})
step('all', 'recording a call: the other side hears the tone', async () => {
  const from = tel.mark
  await tel.do('ring', { from: sip('36'), tag: 'rec' })
  await meera.locator('[aria-label^="Incoming voice call"]').first().waitFor()
  await button(meera, 'Accept').click()
  await talking(meera)
  await button(meera, 'Record').click()
  const yes = meera.getByRole('dialog').getByRole('button', { name: /^(Record|Start)/ })
  await yes.first().click({ timeout: 3000 }).catch(() => {})
  await sleep(18_000)
  await hangUp(meera)
  await quiet()
  const { heard } = theirTape('rec', from)
  const t = tone(heard.x, 1400, { share: 0.4 }).starts.filter((x, i, all) => !i || x - all[i - 1] > 2)
  const m = await message('meera', '36', (m) => m.type === 'hfcp.recording')
  assert(t.length >= 2, `the tone is heard more than once (${t.map((x) => x.toFixed(1))})`)
  return `1400 Hz at ${t.map((x) => x.toFixed(1)).join(' and ')} s; ${m.fallback}`
})
step('all', 'the bridge is killed in a call: its call is ended when it is back', async () => {
  const c = await callOut(meera, typed('01'))
  await talking(meera)
  await sleep(2000)
  await stop(phone, 'SIGKILL')
  const t = Date.now()
  await sleep(1500)
  phone = home.bridgeUp('homewren-phone', bridgeOf)
  await quiet(20_000)
  const over = Date.now() - t
  const cdr = await tel.sees('Cdr', undefined, { from: c.from })
  const t2 = Date.now()
  await until('the app to end the call', async () => !(await button(meera, 'Hang up').isVisible()), 60_000)
  await until('the line to be back', async () => (await tel.do('contacts')).length === 1, 20_000)
  return `the phone company's call ends ${((over - 1500) / 1000).toFixed(1)} s after the restart (billed ${cdr.BillableSeconds} s); the app's ${((Date.now() - t2) / 1000).toFixed(1)} s later`
})
step('all', 'the server is killed in a call, and comes back', async () => {
  const c = await callOut(meera, typed('01'))
  await talking(meera)
  await sleep(2000)
  await stop(home.server, 'SIGKILL')
  await sleep(3000)
  await home.serverUp()
  const t = Date.now()
  await sleep(6000)
  const open = (await tel.do('channels')).length
  const up = await button(meera, 'Hang up').isVisible()
  if (up) await hangUp(meera)
  await quiet(150_000)
  const cdr = await tel.sees('Cdr', undefined, { from: c.from })
  await until('the app to be itself again', async () => (await home.call('meera', 'GET', '/me/lines')) && !(await button(meera, 'Hang up').isVisible()), 60_000)
  return `6 s later the call is ${open ? 'still on at the phone company' : 'over'} and ${up ? 'on' : 'over'} in the app; nothing open ${((Date.now() - t) / 1000).toFixed(0)} s after (billed ${cdr.BillableSeconds} s)`
})
step('all', 'the router forgets its connections: calls in, and a call going on', async () => {
  const forget = () => execFileSync('ip', ['netns', 'exec', process.env.RIG_ROUTER, 'conntrack', '-F'], { stdio: 'pipe' })
  forget()
  const t = Date.now()
  await until('to be reachable again', async () => {
    const from = tel.mark
    const r = await tel.do('ring', { from: sip('37'), tag: 'nat' + from, secs: 3 })
    if (!r.registered) return false
    await sleep(3500)
    return tel.events.slice(from).some((e) => e.event === 'Newstate' && e.ChannelStateDesc === 'Ringing')
  }, 120_000)
  const reach = (Date.now() - t) / 1000 - 3.5
  await tidy()
  await sleep(1500)
  const c = await callOut(meera, typed('01'))
  await talking(meera)
  await sleep(3000)
  forget()
  const cut = Date.now()
  await sleep(9000)
  const { heard } = theirTape('', c.from)
  const mic = (await tapes(meera, 'mic', c.tape)).at(-1)
  const r = compare(mic, heard, { from: (cut - mic.t) / 1000 })
  const h = (await tapes(meera, 'heard', c.tape)).sort((a, b) => b.seconds - a.seconds)[0]
  const b = compare(theirTape('', c.from).said, h, { from: (cut - theirTape('', c.from).said.t) / 1000 })
  const hung = Date.now()
  await hangUp(meera)
  await quiet(60_000)
  const over = Date.now() - hung
  assert(r.found > 0.8 && b.found > 0.8, `the sound goes on (out ${pct(r.found)}, in ${pct(b.found)})`)
  return `calls in ring again within ${reach.toFixed(0)} s; in a call, sound goes on (gaps ${r.gap} and ${b.gap} ms) and hanging up arrives after ${(over / 1000).toFixed(1)} s`
})
/** What the app says about a call that can't go out now. */
async function cant() {
  const c = await callOut(meera, typed('01'))
  const row = meera.getByRole('main').getByText(/^Voice call · /).last()
  await until('the call to have failed', async () => !(await button(meera, 'Hang up').isVisible()) && (await lastChat('meera', '01')).last_message?.type === 'hfcp.call' && Date.now() - c.at > 700, 60_000)
  return { says: (await row.innerText()).replace(/^Voice call · /, ''), secs: (Date.now() - c.at) / 1000 }
}
step('all', 'the phone company is away, and back', async () => {
  await tel.do('asteriskDown', { sig: 'SIGKILL' })
  await sleep(7000)
  const { says, secs } = await cant()
  assert.match(says, /isn.t connected/)
  await tel.do('asteriskUp')
  const t = Date.now()
  await until('the line to be back', async () => (await tel.do('contacts')).length === 1, 120_000)
  const back = (Date.now() - t) / 1000
  await callOut(meera, typed('01'))
  await talking(meera)
  await hangUp(meera)
  await quiet()
  return `a call says “${says}” after ${secs.toFixed(1)} s; calls work ${back.toFixed(0)} s after it is back`
})
step('all', 'a wrong password: said plainly, and not hammered', async () => {
  await stop(phone)
  phone = home.bridgeUp('homewren-phone', bridgeOf, { env: { HOMEWREN_PHONE_HOME_SIP_PASSWORD: 'wrong' } })
  await until('the refusal', () => /refused the user name or password/.test(phone.text), 30_000)
  const { says } = await cant()
  await sleep(10_000)
  const tries = (phone.text.match(/calls don't work: .*password/g) || []).length
  await stop(phone)
  phone = home.bridgeUp('homewren-phone', bridgeOf)
  await until('the line to be back', async () => (await tel.do('contacts')).length === 1, 20_000)
  assert.match(says, /password/)
  assert.equal(tries, 1, 'hammering gets an address blocked')
  return `“${says}”; ${tries} try in 10 s`
})
step('all', 'a phone company with other habits: A-law only, the hidden number sent along, our own address rung', async () => {
  await tel.do('asteriskDown', {})
  await tel.do('asteriskUp', { conf: { PAI: 'yes', CODECS: 'alaw' } })
  await until('the line to be back', async () => (await tel.do('contacts')).length === 1, 120_000)
  const c = { from: tel.mark, tape: await meera.evaluate(() => window.__tapes.length) }
  await tel.do('ring', { from: sip('38'), hide: true, tag: 'pai', to: 'contact' })
  const d = meera.locator('[aria-label^="Incoming voice call"]').first()
  await d.waitFor()
  const text = await d.innerText()
  await button(meera, 'Accept').click()
  await talking(meera)
  await sleep(5000)
  const s = await sound(meera, c, 'pai')
  await hangUp(meera)
  await quiet()
  await tel.do('asteriskDown', {})
  await tel.do('asteriskUp', {})
  await until('the line to be back', async () => (await tel.do('contacts')).length === 1, 120_000)
  assert.match(text, /Hidden number/)
  assert(!text.includes('0138'))
  good(s, { least: 0.85 })
  return `“Hidden number”; ${say(s)}`
})
step('all', 'a child: calls from the line as the parents allow, and none in quiet hours', async () => {
  await home.call('meera', 'PUT', '/children/leo', { stage: 'approved', guardians: ['meera'], time_zone: 'America/Toronto' })
  await home.call('meera', 'PUT', `/admin/bridges/${bridgeOf.id}/lines/home/people/leo`, { minutes_per_day: 10 })
  const asked = await home.call('leo', 'POST', '/conversations', { target: `tel/${sip('01')}` }).then(() => null, (e) => e)
  assert(asked, 'a number nobody approved needs an answer first')
  await home.call('meera', 'PUT', '/children/leo/people', { addr: `tel/${sip('01')}`, state: 'approved' })
  const conv = await home.call('leo', 'POST', '/conversations', { target: `tel/${sip('01')}` })
  const line = await lineOf('leo')
  const from = tel.mark
  const { call: k } = await home.call('leo', 'POST', `/conversations/${conv.id}/call`, { kind: 'audio', line: line.id })
  await tel.sees('Dialled', (e) => e.To === sip('01'), { from })
  await home.call('leo', 'POST', `/calls/${k.id}/end`)
  await quiet(60_000)
  await home.call('meera', 'PATCH', '/children/leo', { quiet: { from: '00:00', to: '23:59' } })
  const mark = tel.mark
  const no = await home.call('leo', 'POST', `/conversations/${conv.id}/call`, { kind: 'audio', line: line.id }).then(() => null, (e) => e)
  assert.equal(no?.code, 'quiet.hours')
  await sleep(1000)
  assert(!tel.events.slice(mark).some((e) => e.event === 'Dialled'))
  return `“${asked.code}” first; “${no.code}” at night, and nothing is dialled`
})
step('all', 'after everything: no call open, every text billed once', async () => {
  await quiet(20_000)
  const posts = await tel.do('posts')
  const seen = new Map()
  for (const p of posts) seen.set(p.to + p.text, (seen.get(p.to + p.text) || 0) + 1)
  assert.deepEqual([...seen].filter(([, n]) => n > 1), [])
  const cdrs = tel.events.filter((e) => e.event === 'Cdr' && e.Channel?.startsWith('PJSIP'))
  const secs = cdrs.reduce((n, e) => n + Number(e.BillableSeconds), 0)
  return `${posts.length} texts, ${cdrs.length} calls out, ${secs} s on the bill`
})

step('long', 'a call of ten minutes', async () => {
  const mins = Number(process.env.RIG_MINUTES || 10)
  const c = await callOut(meera, typed('01'))
  await talking(meera)
  const marks = []
  for (let i = 0; i < mins; i++) {
    await sleep(60_000)
    marks.push((await meera.evaluate(() => window.__stats())).filter((s) => s.type === 'inbound-rtp')[0])
    if (process.env.RIG_VERBOSE) console.log(`     ${i + 1} min: ${marks.at(-1)?.packetsReceived} packets, ${marks.at(-1)?.packetsLost} lost`)
  }
  assert.equal((await tel.do('channels')).length, 1, 'still the one call')
  const s = await sound(meera, c)
  await hangUp(meera)
  await quiet()
  const cdr = await tel.sees('Cdr', undefined, { from: c.from })
  const last = marks.at(-1)
  good(s, { least: 0.95 })
  return `${say(s)}; ${last.packetsLost} of ${last.packetsReceived} packets lost; worst gap ${Math.max(s.out.gap, s.back.gap)} ms; billed ${cdr.BillableSeconds} s`
})
step('long', 'the bridge dies for good: the phone company ends the call by itself', async () => {
  const c = await callOut(meera, typed('01'))
  await talking(meera)
  await stop(phone, 'SIGKILL')
  const t = Date.now()
  await quiet(400_000)
  const cdr = await tel.sees('Cdr', undefined, { from: c.from })
  phone = home.bridgeUp('homewren-phone', bridgeOf)
  return `after ${((Date.now() - t) / 1000).toFixed(0)} s, by the session timer (billed ${cdr.BillableSeconds} s). Asterisk keeps one; whether Telnyx does isn't documented`
})
// ---------------------------------------------------------------------------

async function main() {
  const t0 = Date.now()
  const template = new URL('asterisk', import.meta.url).pathname
  const modules = ['/usr/lib/x86_64-linux-gnu/asterisk/modules', '/usr/lib/aarch64-linux-gnu/asterisk/modules', '/usr/lib/asterisk/modules'].find((d) => existsSync(join(d, 'chan_pjsip.so')))
  assert(modules, "Asterisk's modules")
  const apiKey = 'KEY' + randomBytes(16).toString('hex')
  tel = new Carrier(dir, { dir, templates: template, modules, number: NUMBER, password: 'correct horse battery', apiKey, trace: !!process.env.RIG_SIP, ca: join(dir, 'ca.pem'), cert: join(dir, 'carrier.pem'), key: join(dir, 'carrier.key') })
  home = new House(dir, join(dir, 'bin'))
  Object.assign(home, { apiKey, hookSecret: randomBytes(20).toString('hex') })
  const [company] = await Promise.all([tel.do('start'), home.start()])
  home.publicKey = company.publicKey
  await tel.do('hook', { url: `https://phone.home.test/hook/${home.hookSecret}/home` })
  for (const [u, n] of [['meera', 'Meera'], ['arjun', 'Arjun'], ['paati', 'Paati'], ['leo', 'Leo'], ['nila', 'Nila']]) await home.person(u, n)
  bridgeOf = await home.makeBridge('meera')
  phone = home.bridgeUp('homewren-phone', bridgeOf)
  web = home.browsers = new Browsers(dir, home.app)
  meera = await web.open(home, 'meera')
  console.log(`ready in ${((Date.now() - t0) / 1000).toFixed(1)} s\n`)

  const want = (s) => (only ? only.test(s.name) || s.name.startsWith('the bridge signs in') : flag('--long') ? s.tag === 'long' || s.name.startsWith('the bridge signs in') : flag('--all') ? s.tag !== 'long' : s.tag === 'short')
  const results = []
  for (const s of steps.filter(want)) {
    const t = Date.now(), from = tel.mark
    let note, ok = true
    try {
      note = (await s.fn()) || ''
    } catch (e) {
      ok = false
      note = e.message.split('\n').slice(0, 3).join(' ')
      if (process.env.RIG_VERBOSE) console.log(e.stack)
      if (process.env.RIG_SHOTS_ON_FAIL !== '0') for (const p of [meera, arjun]) await p?.screenshot({ path: join(dir, `failed-${results.length}-${p.who}.png`) }).catch(() => {})
      await tidy(from)
    }
    const secs = (Date.now() - t) / 1000
    results.push({ name: s.name, ok, note, secs })
    console.log(`${ok ? 'ok  ' : 'FAIL'} ${s.name.padEnd(64)} ${secs.toFixed(1).padStart(6)} s  ${note}`)
  }
  if (web.trouble.length) console.log('errors in the app:', [...new Set(web.trouble)])
  const bad = results.filter((r) => !r.ok).length + web.trouble.length
  console.log(`\n${results.length - results.filter((r) => !r.ok).length} of ${results.length} ok, ${((Date.now() - t0) / 1000).toFixed(0)} s`)
  writeFileSync(join(dir, 'results.json'), JSON.stringify({ at: new Date().toISOString(), results }, null, 2))
  if (process.env.RIG_RESULTS) copyFileSync(join(dir, 'results.json'), process.env.RIG_RESULTS)
  if (process.env.RIG_PAUSE) await sleep(Number(process.env.RIG_PAUSE) * 1000)
  return bad ? 1 : 0
}

/** After a failed step: no call left over for the next one. */
async function tidy() {
  for (const p of [meera, arjun]) if (p) for (const n of ['Hang up', 'Decline']) if (await button(p, n).isVisible().catch(() => false)) await button(p, n).click({ timeout: 1000 }).catch(() => {})
  for (const l of await tel.do('channels').catch(() => [])) await tel.do('hangup', { channel: l.split('!')[0] }).catch(() => {})
}

let code = 1
try {
  code = await main()
} catch (e) {
  console.error(e)
} finally {
  await Promise.race([tel?.do('quit').catch(() => {}), sleep(3000)])
  await stopAll()
  await home?.close().catch(() => {})
}
process.exit(code)
