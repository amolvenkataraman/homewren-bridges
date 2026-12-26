# homewren-phone: real phone numbers for HFCP

Calls and texts on a real Canadian or US number, in the same apps as the
rest of the household chat. The number lives at a phone company you choose
(Telnyx, Twilio, VoIP.ms, or any SIP provider for calls only), and this
bridge connects it to your HFCP server through the Bridges profile (spec §10,
calls in §10.11).

- Each phone number you talk to is one chat: texts, pictures, calls, missed
  calls and voicemail together.
- One bridge serves **one owner** and any number of lines. The owner gets
  every call and text. An admin can let other people at home **make calls**
  from a line, and the owner can pass a call to them.
- **Nothing needs to be reachable from the internet.** The bridge only makes
  connections out. No port forwarding, no STUN, no TURN.
- It is one static program without CGO.

The phone company sees and hears everything on the number, like any phone
company: every phone chat has a **red lock**, and the apps say why. The part
from your home to the provider is encrypted (TLS and SRTP), and the bridge
refuses to work without that unless you say so for one line.

Licence: AGPL-3.0-or-later.

> **911.** Neither the apps nor the bridge will dial 911, 112, 933 or other
> emergency numbers: use a mobile or landline phone. Register your address
> with the provider all the same, keep it current, and do not rely on this
> app for 911; it fails when your internet or power is out.
> ([FCC on VoIP and 911](https://www.fcc.gov/consumers/guides/voip-and-911-service))

## What works without open ports

This is the normal way to run it. "Yes" means the bridge connects out or
asks the provider; nothing connects in.

| Provider | Calls in | Calls out | Texts in | Texts out |
| --- | --- | --- | --- | --- |
| **Telnyx** | yes (SIP registration) | yes | **by polling, see the warning** | texts yes; pictures no¹ |
| **Twilio** (`twilio`) | yes (registration with a SIP Domain, and a TwiML Bin) | yes | yes (polling) | texts yes; pictures no¹ |
| **Twilio trunk** (`twilio-trunk`) | **no**: Twilio must reach you | yes | yes (polling) | texts yes; pictures no¹ |
| **VoIP.ms** | yes (SIP registration) | yes | yes (polling) | texts and pictures yes |
| **Other SIP** (`sip`) | yes (registration) | yes | no texts | no texts |

¹ Telnyx and Twilio fetch outgoing pictures from a public address. Without
one the bridge doesn't send the picture and says so at the message, in the
app. Received pictures work everywhere.

> **Telnyx texts without open ports: test this first.** Telnyx documents
> only webhooks for received texts; it has no list of received messages. The
> bridge reads two of its logs instead (message detail records, then each
> message; and webhook deliveries). That these contain received texts in time is
> **our reading of their documents, not something we have tried on a real
> account**. Before you rely on it, text the number from a mobile and see that
> it arrives. If it doesn't, open the one webhook path below, or keep the
> number at Twilio or VoIP.ms, whose APIs list received texts.
> The bridge needs message redaction switched **off** at Telnyx.

Everything here was tested against pretend providers only, never a real one.
For Telnyx the pretence is a close one ("The phone rig" at the end), and "First
day with a real number" lists what only a real account can show.

## 1. Register the bridge

In the web app: *Settings › Bridges › Add a bridge › Phone number*, choose
the provider, and keep the token it shows once (`HOMEWREN_BRIDGE_TOKEN`). Then an
**admin**, under *Admin › Bridges*, approves it (these companies are on HFCP's
refused list, so a bridge made by someone who isn't an admin waits for that)
and turns on *Carries calls*. Until then only texts work.

Or by API: `POST /v1/me/bridges` with `{"net": "tel", "name": "Phone",
"federated": false, "reaches": ["sip.telnyx.com", "api.telnyx.com"]}`, then
`PATCH /v1/admin/bridges/{id}` with `{"allow_refused": true, "allow_calls": true}`.

## 2. Configure

`phone.json` (no secrets in it):

```json
{
  "hfcp_url": "https://chat.home.example/v1",
  "state_dir": "phone-state",
  "lines": [{
    "id": "home",
    "number": "+14155550100",
    "label": "Home",
    "provider": "telnyx",
    "sip": {"user": "the SIP username"}
  }]
}
```

Secrets come from the environment, or from files (`NAME_FILE` names the
file; setting both is an error). `HOME` below is the line's `id` in capitals:

| Name | What |
| --- | --- |
| `HOMEWREN_BRIDGE_TOKEN` | the bridge's token |
| `HOMEWREN_PHONE_HOME_SIP_PASSWORD` | the SIP password |
| `HOMEWREN_PHONE_HOME_API_KEY` | for texts: Telnyx API key, Twilio API key secret (or auth token), VoIP.ms API password |
| `HOMEWREN_PHONE_HOME_WEBHOOK_KEY` | webhooks only: Telnyx public key, Twilio auth token |
| `HOMEWREN_PHONE_WEBHOOK_SECRET` | webhooks only: 20 or more random characters |

```
CGO_ENABLED=0 go build -o homewren-phone ./cmd/homewren-phone
HOMEWREN_BRIDGE_TOKEN=… ./homewren-phone -check -config phone.json
HOMEWREN_BRIDGE_TOKEN=… ./homewren-phone -config phone.json
```

All settings of a line, with their defaults:

| Setting | Default | |
| --- | --- | --- |
| `sip.server`, `domain`, `user` | by provider | `host` or `host:port` |
| `sip.transport` | `tls` | |
| `sip.allow_unencrypted` | `false` | **Danger.** See "Encryption" |
| `sip.rtp_ports` | any | `"40000-40100"`, if your firewall wants a range |
| `sip.off`, `texts.off` | `false` | texts only, or calls only |
| `texts.account`, `key_id`, `messaging_service` | | see each provider |
| `texts.poll` | 10 to 30 s | how often to ask for texts |
| `max_calls` | 3 | at the same time; the last one is only for calling out |
| `max_calls_per_day`, `max_minutes_per_day`, `max_texts_per_day` | 50, 300, 200 | outgoing |
| `max_minutes_in_per_day` | 600 | incoming, voicemail included |
| `max_voicemail_minutes_per_day` | 60 | |
| `max_call_minutes` | 240 | one call |
| `allow_international`, `allow_premium` | `false` | see "Numbers it won't call" |
| `allow_prefixes` | none | `["+44"]` opens single countries |
| `cost` | the provider's price below | `{"out_per_minute": 0.005, "in_per_minute": 0.0032, "currency": "USD"}`, for the estimates in the apps |
| `voicemail` | on | see "Voicemail" |

## 3. Set up the provider

Menus change; the names below were read in the providers' documents in
December 2026.

**Before you port a number:** set everything up with a cheap new number
first, test calls and texts both ways, then port. Don't cancel the old
service yourself; the port does it, and cancelling early can lose the number.
Ask the new provider to move **texting** too: calls and texts are ported
separately, and texts can lag by days. Some banks refuse to send codes to
numbers at internet providers, so move those logins first.

### Telnyx

1. Buy a number, or start a port (*Numbers*).
2. *Voice › SIP Trunking*: make a **Credentials** connection. Its username
   goes in `sip.user`, its password in `HOMEWREN_PHONE_HOME_SIP_PASSWORD`.
3. In the connection: **Encrypted media: SRTP**. Inbound number formats:
   **+E.164** for both the called and the calling number. Codecs: G.711U and
   G.711A.
4. Make an **Outbound Voice Profile** (Canada and US only, with a daily
   spending limit), and put the connection in it. Without one no call goes out.
5. Give the number to the connection. In Canada `"sip": {"server":
   "sip.telnyx.ca"}` is closer.
6. Texts: make a **Messaging Profile**, give the number to it, and make an
   API key for `HOMEWREN_PHONE_HOME_API_KEY`. Leave message redaction off. The
   delivery log only fills when the profile has a webhook URL: use a host name
   **you own** (it doesn't have to answer), never someone else's.
7. To text US numbers, register for 10DLC (below).

`reaches`: `sip.telnyx.com` (or `.ca`), `api.telnyx.com`.

### Twilio

Twilio only sends calls to a registered device through a **SIP Domain**; its
Elastic SIP Trunks need an open port for incoming calls. So:

1. Buy or port a number.
2. *Voice › SIP Domains*: make `yourname.sip.twilio.com`. Make a **Credential
   List** with one user (the username can be `home`; the password at least 12
   characters), and choose it for both *Voice authentication* and *SIP
   registration*. Turn on **SIP Registration** and **Secure Media**.
3. *TwiML Bins*, **incoming**. Give it to the number as "A call comes in":
   ```xml
   <Response><Dial><Sip>sip:home@yourname.sip.twilio.com;transport=tls</Sip></Dial></Response>
   ```
4. *TwiML Bins*, **outgoing**. Give it to the SIP Domain as its Voice URL,
   with your own number as the caller:
   ```xml
   <Response><Dial callerId="+14155550100">{{#e164}}{{To}}{{/e164}}</Dial></Response>
   ```
5. Under *Voice geographic permissions* leave only Canada and the US.
6. Texts: make an API key. `texts.account` is the account's `AC…`, `key_id`
   the key's `SK…`, and its secret is `HOMEWREN_PHONE_HOME_API_KEY`. With a
   Messaging Service (10DLC) put its `MG…` in `messaging_service`.

```json
{"id": "home", "number": "+14155550100", "provider": "twilio",
 "sip": {"server": "yourname.sip.twilio.com", "user": "home"},
 "texts": {"account": "AC…", "key_id": "SK…"}}
```

Not confirmed by Twilio's documents: that the leg to a registered device is
encrypted in every case. If it isn't, the bridge refuses the call rather
than taking it unencrypted.

Trunk instead (`"provider": "twilio-trunk"`): cheaper calls out. Set
`sip.server` to `yourname.pstn.twilio.com` with a credential list and *Secure
Trunking*. Calls **in** then need `sip.listen` (for example `0.0.0.0:5061`),
`cert_file`, `key_file`, an open port, and `allow_from` with Twilio's
[signalling addresses](https://www.twilio.com/docs/sip-trunking/ip-addresses).

`reaches`: your SIP or trunk host, `api.twilio.com`.

### VoIP.ms

These steps come from other people's projects, not VoIP.ms's own pages.

1. Order a number, or port one. Choose a server near you, such as
   `toronto1.voip.ms`, for the number **and** in `sip.server`: they must be
   the same.
2. *Sub Accounts*: make one for the bridge. Its full name (`123456_home`)
   goes in `sip.user`. Turn on **Encrypted SIP Traffic**; codecs G.711U and
   G.711A only.
3. Route the number to that sub account, and turn on **SMS/MMS** for it.
4. *Main Menu › SOAP and REST/JSON API*: set an API password
   (`HOMEWREN_PHONE_HOME_API_KEY`), enable the API, and **allow your home's
   public IP address**. If that address changes, texts stop until you change
   it there. `texts.account` is the e-mail address you log in with.
5. The API sends 100 texts a day unless you ask them for more.

`reaches`: the server (`toronto1.voip.ms`), `voip.ms`.

### Any other SIP provider

`"provider": "sip"` with `sip.server`, `sip.user` and the password. Calls
only. It must offer TLS, SRTP (SDES, AES_CM_128_HMAC_SHA1_80) and G.711.

### At every provider

- **Turn the provider's own voicemail off**, and any "forward when not
  registered" you don't want. Otherwise it may answer before you do.
- Set the limits under "What limits the cost" below. The bridge's caps
  protect against a leaked bridge token, not against a leaked SIP password.
- **Texting US numbers needs 10DLC registration**, from Canadian numbers too.
  Until it is done, texts to the US are refused and the app shows why.
  Twilio takes sole proprietors in the US and Canada; for Canadians at
  Telnyx, ask their support first. Receiving needs no registration.

## What limits the cost

The bridge counts minutes before they are used and on disk, so calls at the
same time or a crash can't get past a day's cap. Days are UTC. When a cap is
reached it writes to you, and callers get a busy signal and show up as missed
calls (several from one number within ten minutes as one or two entries). When you hang up while the provider can't be reached, it repeats the
hangup until the provider confirms it, for a day and over restarts, and tells
you after two minutes that a call may still be running. After a crash it does
the same for the calls it had, whether or not your chat server is up.

**One thing it can't do:** if your home loses its internet or power during a
call and it *stays* away, nothing at home can end that call. The bridge asks
the provider for a session timer of three minutes (RFC 4028): a provider that
takes part ends a call nobody confirms any more. We have not seen any of the
three do it on a real account. The bridge itself never hangs up because of the
timer while audio still comes in. Without it the call ends when the other person
hangs up, or at the provider's own limit. So set these at the provider:

- **A maximum call length.** VoIP.ms: *Account Settings*, "Max. Call Time",
  one for the US and Canada and one for international calls (from their wiki;
  not tried). Twilio ends every call after four hours; for less, put `timeLimit`
  (seconds) in both TwiML Bins: `<Dial timeLimit="7200" …>`. Telnyx: we found no
  such setting for SIP connections in its documents; ask support.
- **A spending limit.** Telnyx: the daily limit in the Outbound Voice Profile
  (it resets at midnight UTC); also set its highest price a minute and number of
  calls at once.
- **Prepaid, with automatic refill off.** The balance is then the most you can lose.

### Numbers it won't call

Emergency numbers, always. Unless you allow them, also other countries and the
Caribbean +1 codes (`allow_international`, or one country with
`allow_prefixes`), and numbers that can cost far more than their country
(`allow_premium`): 900 and 976, codes that belong to no place (500 and its
relatives, 600, 700, 710), satellite phones and international networks (+870,
+881, +882, +883), and countries' paid ranges that we know of, such as +44 9
and +49 900. `allow_international` and a country's prefix don't open that last
group; naming the range itself does (`"+44906"`). The list can't be
complete: the provider's limits are the last guard.

## What it costs

US dollars, rough, read 2026-12-21. Taxes and carrier fees come on top.

| | Telnyx | Twilio | VoIP.ms ² |
| --- | --- | --- | --- |
| Number, a month | 1.10 (with texts) | 1.15 | from 1.10 |
| A text | 0.004 | 0.0083 | 0.0075 |
| A picture, out / in | 0.015 / 0.005 | 0.022 / 0.0165 | 0.02 |
| A minute out | from 0.005 | about 0.018 (SIP Domain); 0.010 (trunk) | 0.009 |
| A minute in | from 0.0032 | about 0.0125 (SIP Domain); 0.0045 (trunk) | 0.009 |
| Porting in | free | about 7 (Canada) ² | free |
| 911, a month | 1.50 | 0.75 | 1.50, and 1.50 once |

² From secondary sources.

US carriers add about 0.0035 to 0.005 a text, Canadian ones 0.0064 to 0.0087
at Twilio. 10DLC as a sole proprietor: 4.50 and 15 once, 2 a month. Twilio
charges 75 for a 911 call from a number without a registered address.

Telnyx bills calls by the started minute, in and out: 11 seconds cost a minute
([support article](https://support.telnyx.com/en/articles/1130659)). Voicemail
is a call too. A text that fails after it left Telnyx is still billed.

Sources: [Telnyx messaging](https://telnyx.com/pricing/messaging),
[SIP](https://telnyx.com/pricing/elastic-sip),
[numbers](https://telnyx.com/pricing/numbers),
[porting](https://telnyx.com/products/number-porting),
[10DLC](https://telnyx.com/resources/10dlc);
[Twilio messaging](https://www.twilio.com/en-us/sms/pricing/ca),
[trunking](https://www.twilio.com/en-us/sip-trunking/pricing/ca),
[voice](https://www.twilio.com/en-us/voice/pricing/ca),
[error 30034](https://www.twilio.com/docs/api/errors/30034).

## Calls

- Incoming calls ring all of the owner's devices. When the owner is already
  on a call, the caller goes to voicemail.
- **People who can call.** *Admin › Bridges › the line*: only an admin adds
  someone, with an optional number of minutes a day. The owner can remove
  them. They can call from the line and take calls the owner passes on, in
  chats of their own. They can't text, and see none of the owner's chats,
  texts or call log. Taking someone off ends their call at once. In the apps
  the owner and admins see who used a line, how long and about what it cost,
  without the numbers. **That doesn't make the numbers a secret:** the bridge
  has to dial them, so whoever holds its token or runs its computer can see
  them, and they are on the provider's bill. The person is told that. The
  bridge deletes the number once the call's end is confirmed; its state file
  loses the last trace when it is next tidied, at the latest at a restart.
- **Strangers.** If your contact rules hold strangers as requests, nothing
  rings: the missed call and any voicemail wait in your requests. Someone you
  declined gets a busy signal.
- **Transfer.** *Ask first* puts the caller on hold while you talk, then you
  hand the call over or take it back. *Transfer now* rings the other person
  at once. If they decline or don't answer, the call comes back to you, and
  then goes to voicemail; the caller hears a hold tone, not silence. Nothing
  changes at the phone company.
- **Who is calling.** The number, or "Hidden number" when the caller hides it,
  also when the phone company sends it along. Names that phone companies look
  up (CNAM) aren't shown.
- **Behind a home router** the bridge keeps the connection open itself. After a
  router restarts, calls come in again within about 45 seconds; a call going on
  keeps its sound, and hanging up gets through in about 10. If your router has "SIP ALG", turn it off.
- Strangers can't ring you over the internet: anything not from the provider
  is dropped before it is read.

### Voicemail

When nobody answers for 25 seconds, or the owner declines or is busy, the
bridge answers, plays the greeting and a beep, and records. The message
arrives in the owner's chat with the caller, playable in the apps. Picking up
while someone is talking connects the call.

```json
"voicemail": {"after": "25s", "greeting": "greeting.wav", "max": "3m", "silence": "8s"}
```

`"off": true` turns it off. **Record your own greeting and say in it that a message
is being recorded**, for example: "This is Alice. Please leave a message after
the tone; it will be recorded." The bundled greeting is only tones and can't say
so. It is a WAV file, 16-bit mono 8000 Hz: name it in the config (an absolute
path), or send it to the bridge in its chat with the text `greeting home`.

The bridge records only voicemail. A voicemail waits in
`state_dir` (mode 0600) while your server is down, and is deleted once
delivered. Messages under a second and a half are dropped.
One that your server refuses is tried for three days; then its name ends in
`.refused` and the bridge leaves it alone. It is an ordinary WAV file.

### Recording a call

Anyone in a call can record it in their app, if the server's admin allows it.
Your server does the recording. The bridge tells the person on the phone: two
short tones (1400 Hz) when it starts and one every 15 seconds, in place of the
voice for a moment. The server starts to record only after the bridge has
played the first tones, and stops when the call is transferred. In many places
the law wants more than a tone: say that you're recording as well.
The bridge can confirm that the tone was sent, not that the person heard it. And
anyone in a call can record it on their own phone, which no server can see. If
the admin leaves recording to "only the person who started the call", you can
still record an incoming call you answered.

## Texts

- Sent and received texts and pictures; group texts arrive in the sender's chat with a note that others were in it.
- A text is **never sent twice**: when the answer of a provider is lost, the
  bridge looks for the text there before it tries again. If it can't tell, it marks it as not delivered.
- When Telnyx says a daily spending limit is reached or the account is out of
  money, the text is marked as not delivered at once, with the reason.
- After an outage it brings over what came in the meantime, up to
  `catchup_max_age` (`"72h"`), and says so when there may be more.
- A text your server won't take (its sender is declined or refused by your
  contact rules, say) is skipped, and the bridge tells you, at most once a day
  for each reason. `refused` lists them; the provider still has the text.
  A picture that is too big for your server is left out, and the text says so.
- If the state file is damaged (`state.jsonl`: a full disk, a power cut), the
  bridge keeps everything readable, leaves a copy of the file beside it as
  `state.jsonl.damaged-<date>`, and tells you. The copy holds phone numbers:
  delete it when you don't need it.
- Texts from codes, names and e-mail gateways (7726, MYBANK) arrive too, but
  can't be answered.
- Write to the bridge itself for `status`, `refused`, `use home for +1 415 555 0123`
  (which line texts someone) and `greeting home`.

### Webhooks (optional)

With a webhook, texts arrive at once, and Telnyx and Twilio can fetch your
pictures. It means one address reachable from the internet:

```json
"webhook": {"listen": "127.0.0.1:8099", "public_url": "https://phone.home.example"}
```

At the provider, set `https://phone.home.example/hook/<HOMEWREN_PHONE_WEBHOOK_SECRET>/home`.
In your reverse proxy pass on **only** `/hook/` (and `/file/` for pictures),
keep these paths out of the access log, and for Telnyx allow only
`192.76.120.192/27`. Telnyx and Twilio sign their requests and the bridge
refuses anything unsigned, altered or old. VoIP.ms doesn't sign, so its hook only makes the
bridge ask VoIP.ms. Don't use a tunnel company that decrypts the traffic: it
could read your texts.

## Encryption

SIP over TLS with the certificate checked, and SRTP for the sound, are
required. `"allow_unencrypted": true` turns that off **for one line**: anyone
between your home and the provider can then listen to its calls and read its
SIP traffic. The bridge warns in its log at every start. Encryption ends at the
provider either way; the rest of the phone network is not encrypted.

## Running in production

One instance per owner, as a systemd template unit: `homewren-phone@alice` reads
`/etc/homewren-phone/alice.json` and keeps its state in `/var/lib/homewren-phone/alice/`.
With the config's `state_dir` set to that folder:

```
useradd --system --home-dir /var/lib/homewren-phone --shell /usr/sbin/nologin homewren-phone
install -o root -g root -m 0755 homewren-phone /usr/local/bin/homewren-phone
install -d -o root -g root -m 0755 /etc/homewren-phone
# the secrets, root-only: systemd hands them to the service
install -m 0600 /dev/stdin /etc/homewren-phone/alice.hfcp-token      # paste, then Ctrl-D
install -m 0600 /dev/stdin /etc/homewren-phone/alice.sip-password
install -m 0600 /dev/stdin /etc/homewren-phone/alice.api-key
```

`/etc/systemd/system/homewren-phone@.service` (the line's id here is `home`):

```ini
[Unit]
Description=Homewren phone bridge for %i
Wants=network-online.target homewren.service
After=network-online.target homewren.service

[Service]
Type=simple
User=homewren-phone
Group=homewren-phone
ExecStart=/usr/local/bin/homewren-phone -config /etc/homewren-phone/%i.json
Restart=always
RestartSec=5
LoadCredential=hfcp-token:/etc/homewren-phone/%i.hfcp-token
LoadCredential=sip-password:/etc/homewren-phone/%i.sip-password
LoadCredential=api-key:/etc/homewren-phone/%i.api-key
Environment=HOMEWREN_BRIDGE_TOKEN_FILE=%d/hfcp-token
Environment=HOMEWREN_PHONE_HOME_SIP_PASSWORD_FILE=%d/sip-password
Environment=HOMEWREN_PHONE_HOME_API_KEY_FILE=%d/api-key
StateDirectory=homewren-phone/%i
StateDirectoryMode=0700
WorkingDirectory=/var/lib/homewren-phone/%i
UMask=077
NoNewPrivileges=yes
CapabilityBoundingSet=
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX AF_NETLINK
RestrictNamespaces=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes
SystemCallArchitectures=native
SystemCallFilter=@system-service
SystemCallErrorNumber=EPERM

[Install]
WantedBy=multi-user.target
```

A second bridge on the same state stops at once (it holds a lock). When the
HFCP server is down, texts wait at the provider or in `state_dir`, and callers
get voicemail. Back up `state_dir` with the server: it is what prevents a
text from being sent twice.

If a token or password leaks: a new bridge token comes from *Settings ›
Bridges* and ends the old one at once. With a stolen bridge token someone can
read and write the owner's phone chats, see each number called while the call is on, but can't call or text from
the number (that needs the provider's secrets), and can't join other calls at
home. A leaked SIP password or API key can cost money: change it at the
provider.

### Upgrading from `hcp-phone`

The program, its settings and its folders have new names; the state file is
the same. Move it along: with an empty state folder the bridge no
longer knows its chats, nor which texts it already handled.

```
systemctl disable --now hcp-phone@alice
useradd --system --home-dir /var/lib/homewren-phone --shell /usr/sbin/nologin homewren-phone
mv /var/lib/hcp-phone /var/lib/homewren-phone
chown -R homewren-phone: /var/lib/homewren-phone
mv /etc/hcp-phone /etc/homewren-phone
mv /etc/homewren-phone/alice.hcp-token /etc/homewren-phone/alice.hfcp-token
```

In `alice.json`, `hcp_url` is now `hfcp_url`, and `state_dir` points at the new
folder. `HCP_…` in the environment is now `HOMEWREN_…`. Then install the
program and the unit above. A setting left under its old name stops the
bridge, and it says which.

## Tests

```
DATABASE_URL=postgres://homewren:homewren@localhost:5432/homewren?sslmode=disable go test ./...
```

`bridge` runs a real `homewren`, built from `../../homewren` (or
`$HOMEWREN_SRC`), with its own database, the bridge, a fake SIP provider behind
a fake home router (`fakesip`) and fake texting APIs (`faketext`), with real
sound measured at both ends. No test contacts a provider.

### The phone rig

The Go tests' pretend providers were written along with the bridge, so they
share its misunderstandings. The rig puts other programs in Telnyx's place and
uses the phone as a household does:

```
sudo DATABASE_URL=postgres://… phone/rig/run.sh   # about a minute
  --all                   every step, about eight minutes
  --long                  a call of ten minutes, and a bridge that never comes back
  --only 'busy|voicemail' some steps
  --shapes                afterwards, read all the mock said with Telnyx's own Python client
```

- **Real:** Homewren, homewren-phone, the web app in Chromium with a spoken text as its
  microphone, a home router (Linux NAT) in between.
- **Pretend:** the phone company. Calls are [Asterisk](https://www.asterisk.org),
  set up as Telnyx describes its SIP connections with a login: TLS, digest, SRTP,
  G.711. Behind it are people who pick up, are busy, decline, don't answer, hang
  up, or want keys pressed. Texts are `rig/carrier.mjs`, a server for Telnyx's
  messaging API with signed webhooks.
- **Nothing gets out.** It all runs in network namespaces without a way out, with
  numbers from 555-0100 to 0199, which belong to nobody. It needs root for that.
- **Measured:** what was said against what arrived at the other end, and what the
  phone company would bill.

It needs Ubuntu's `asterisk espeak-ng ffmpeg conntrack iptables iproute2
postgresql-client`, Node 22, and Playwright with Chromium. `RIG_WORK` keeps the
logs in a folder of yours, `RIG_VERBOSE=1` prints errors in full, `RIG_SIP=1`
logs every SIP message.

### First day with a real number

What a pretend Telnyx can't show, most important first:

1. **Does a call end when home disappears?** Call a mobile, pull the bridge
   computer's network cable, and leave both. Asterisk ends such a call after three
   minutes by the session timer; Telnyx doesn't document one. If it stays open,
   the outbound voice profile's daily limit is your only guard.
2. **Do received texts show up in its logs** without a webhook, and how fast?
3. **Calls both ways, with sound**, from and to a mobile: that its login, SRTP
   and number formats are as documented.
4. **Which answer it gives** for busy, declined, no answer and a wrong number:
   the log line "the phone company refused a call" has its words.
5. **A hidden caller:** call from a mobile with the number withheld.
6. A new account may only call numbers verified there, until its level is raised.
