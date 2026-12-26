# homewren-discord: a Discord bridge for HFCP

Bridges Discord into an HFCP household server through the Bridges profile
(spec §10). It runs as a **Discord bot account**, never as a user account:
self-bots break Discord's terms and get accounts banned.

One bridge serves **one owner**: the HFCP person it is set up for (spec
§10.1). Every portal is theirs, and the bridge sees nothing else of the
household. Each person who wants Discord at home runs their own bridge with
their own bot.

- Each linked Discord channel is one HFCP group conversation (a *portal*).
- Each DM with the bot is one HFCP direct conversation between the owner and
  that Discord person.
- Discord people appear at home as bridged users, `Name (Discord)`, with
  addresses like `discord/80351110224678912` (the Discord user ID).
- In a channel, HFCP messages go out through a webhook under the sender's
  name. In a DM the bot speaks for its owner: their messages come from the
  bot as written. Anyone else from home would be labelled `**Name**: …`
  (Discord has no webhooks in DMs), though DM portals normally hold only
  the owner. Nothing pings anyone (`@everyone` stays text).
- Edits, deletes, replies, reactions (Unicode emoji) and files cross both
  ways. Discord has no read receipts, so the bridge declares
  `edit, delete, reactions, replies, files` and apps hide read markers there.
- Every portal is `tier: external` with a **red lock** naming Discord:
  Discord is on the refused list (`platforms`), so it sees everything said
  in a bridged channel or DM, and the apps say so.

Licence: AGPL-3.0-or-later. Dependencies: the Go standard library and
`github.com/coder/websocket`.

## 1. Make the bot on Discord

1. Open the Discord developer portal (discord.com/developers/applications),
   **New Application**, name it (for example "Home chat").
2. **Bot** tab: **Reset Token** and copy the token. This is
   `DISCORD_BOT_TOKEN`. Keep it secret; anyone with it is your bot.
3. Still on **Bot**, under *Privileged Gateway Intents*, switch on
   **Message Content Intent**. Without it Discord sends empty message text
   and the bridge stops with close code 4014. (Bots in more than 100 servers
   need Discord's approval for it; a household bot never gets near that.)
   The bridge also uses the unprivileged intents Guilds, Guild Messages,
   Guild Message Reactions, Direct Messages and Direct Message Reactions.

   Optional: **Presence Intent** too, to see in HFCP whether Discord people
   are online, idle or in do not disturb (see "Presence"). Without it the
   bridge works the same and shows nobody's presence.
4. Switch **Public Bot** off, so only you can add it to servers.
5. **OAuth2 → URL Generator**: scope `bot`; permissions *View Channels*,
   *Send Messages*, *Read Message History*, *Add Reactions*, *Attach Files*,
   *Manage Webhooks* (for per-person names) and, if you want deletions at
   home to remove Discord people's messages too, *Manage Messages*. Open the
   URL and add the bot to your server.
6. In Discord, *Settings → Advanced → Developer Mode* lets you right-click a
   channel or a person and **Copy Channel ID** or **Copy User ID**.

## 2. Register the bridge on the HFCP server

The owner registers it for themselves (the web app's bridge settings, or
the API):

```
POST /v1/me/bridges
{"net": "discord", "name": "Discord", "federated": false,
 "reaches": ["discord.com", "gateway.discord.gg", "cdn.discordapp.com", "media.discordapp.net"]}
```

Discord is on the refused list, so a bridge made by someone who isn't an
admin waits (`needs_approval: true`; its token answers `bridge.pending`)
until an admin approves it with `PATCH /v1/admin/bridges/{id}`
`{"allow_refused": true}`. An admin can also make one for someone, approved
at once:

```
POST /v1/admin/bridges
{"owner": "alice", "net": "discord", "name": "Discord", "federated": false,
 "reaches": ["discord.com", "gateway.discord.gg", "cdn.discordapp.com", "media.discordapp.net"]}
```

The answer has `{bridge, token}`. The token (`hfcp_bridge_…`) is shown once:
this is `HOMEWREN_BRIDGE_TOKEN`. `POST /v1/me/bridges/{id}/token` issues a new
one if it leaks. A person has at most one Discord bridge. Its own user is
`*discord/<owner>` (for Alice, `*discord/alice`), and only the owner can
talk to it. There is nothing to grant: the bridge acts for its owner
because they set it up.

## 3. Configure and run

`discord-bridge.json`:

```json
{
  "hfcp_url": "https://chat.home.example/v1",
  "state": "discord-state.json",
  "links": [{"channel": "112233445566778899"}]
}
```

- `hfcp_url`: the `api` URL from the server's `/.well-known/hfcp`.
- `state`: the mapping table (channels, DMs, messages, users): a snapshot,
  plus `<state>.journal` with the changes since (one synced line each,
  folded into the snapshot once it passes 1 MiB). Both hold webhook tokens,
  so both are mode 0600. Back them up together, with the server. While the
  bridge runs it holds a lock (`flock`) on `<state>.lock`: a second bridge
  on the same state exits at once ("in use by another homewren-discord").
  Message mappings are pruned at start and daily: those older than 30 days,
  and beyond the newest 10,000 per channel, go (see Limits).
- `links`: channels to bridge at start (optional: the owner can open them
  from HFCP instead). Their portals belong to the owner.
- Optional: `max_file_bytes` (default 10 MiB, Discord's upload limit for
  bots), `webhook_name` (default "HFCP bridge").
- Optional: `catchup_max_age` (a duration such as `"72h"` or `"6h30m"`;
  default `"72h"`) and `catchup_max_messages` (default `1000` per
  channel): how far back the catch-up goes after missed events (see
  "Catch-up" below). They are config-file settings only; no environment
  variables override them.
- Files from before the one-owner model still load: `admins` and a link's
  `owner` are ignored (with a log line), and an old state file is moved to
  the new format on start (`dc.<id>` addresses become `discord/<id>`, as
  the server renamed them; webhooks, portals and message mappings stay).

```
go build -o homewren-discord ./cmd/homewren-discord
HOMEWREN_BRIDGE_TOKEN=hfcp_bridge_… DISCORD_BOT_TOKEN=… ./homewren-discord -config discord-bridge.json
```

The tokens can also come from files: `HOMEWREN_BRIDGE_TOKEN_FILE` and
`DISCORD_BOT_TOKEN_FILE` name them (surrounding whitespace is trimmed).
A named file that is missing, unreadable or empty stops the bridge with an
error, as does setting both `NAME` and `NAME_FILE`; it never falls back.
The config file holds no tokens.

## Running in production

Run one instance per owner, as a systemd template unit:
`homewren-discord@alice.service` reads `/etc/homewren-discord/alice.json` and keeps
its state in `/var/lib/homewren-discord/alice/`.

```
useradd --system --home-dir /var/lib/homewren-discord --shell /usr/sbin/nologin homewren-discord
install -o root -g root -m 0755 homewren-discord /usr/local/bin/homewren-discord
install -d -o root -g root -m 0700 /etc/homewren-discord
# the tokens, root-only: systemd hands them to the service (LoadCredential)
install -m 0600 /dev/stdin /etc/homewren-discord/alice.hfcp-token     # paste, then Ctrl-D
install -m 0600 /dev/stdin /etc/homewren-discord/alice.discord-token
```

`/etc/homewren-discord/alice.json` (root-owned, 0644 is fine: no secrets):

```json
{
  "hfcp_url": "https://chat.home.example/v1",
  "state": "/var/lib/homewren-discord/alice/discord-state.json"
}
```

`/etc/systemd/system/homewren-discord@.service`:

```ini
[Unit]
Description=Homewren Discord bridge for %i
# Start after homewren when it runs here (adjust the name to your homewren unit).
# The bridge also waits for homewren itself, so this is about order, not need.
Wants=network-online.target homewren.service
After=network-online.target homewren.service

[Service]
Type=simple
User=homewren-discord
Group=homewren-discord
ExecStart=/usr/local/bin/homewren-discord -config /etc/homewren-discord/%i.json
Restart=always
RestartSec=5
# Tokens as credentials: readable only by this service, never in the
# environment of anything else.
LoadCredential=hfcp-bridge-token:/etc/homewren-discord/%i.hfcp-token
LoadCredential=discord-bot-token:/etc/homewren-discord/%i.discord-token
Environment=HOMEWREN_BRIDGE_TOKEN_FILE=%d/hfcp-bridge-token
Environment=DISCORD_BOT_TOKEN_FILE=%d/discord-bot-token
# State: /var/lib/homewren-discord/%i, owned by the service user, 0700.
StateDirectory=homewren-discord/%i
StateDirectoryMode=0700
WorkingDirectory=/var/lib/homewren-discord/%i
UMask=077
# Hardening: it needs only outbound TCP and its state directory.
NoNewPrivileges=yes
CapabilityBoundingSet=
AmbientCapabilities=
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
PrivateUsers=yes
ProtectHostname=yes
ProtectClock=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectKernelLogs=yes
ProtectControlGroups=yes
ProtectProc=invisible
ProcSubset=pid
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
RestrictNamespaces=yes
RestrictRealtime=yes
RestrictSUIDSGID=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes
RemoveIPC=yes
SystemCallArchitectures=native
SystemCallFilter=@system-service
SystemCallFilter=~@privileged
SystemCallErrorNumber=EPERM

[Install]
WantedBy=multi-user.target
```

```
systemctl daemon-reload
systemctl enable --now homewren-discord@alice
journalctl -u homewren-discord@alice -f
```

If your systemd is older than 247 (no `%d`), use a root-owned 0600
`EnvironmentFile=/etc/homewren-discord/%i.env` holding
`HOMEWREN_BRIDGE_TOKEN=…` and `DISCORD_BOT_TOKEN=…` instead of the
`LoadCredential` and `Environment` lines.

### Upgrading from `hcp-discord`

The program, its settings and its folders have new names; the state file is
the same. Move it along: with an empty state folder the bridge no
longer knows its chats, nor which messages it already carried.

```
systemctl disable --now hcp-discord@alice
useradd --system --home-dir /var/lib/homewren-discord --shell /usr/sbin/nologin homewren-discord
mv /var/lib/hcp-discord /var/lib/homewren-discord
chown -R homewren-discord: /var/lib/homewren-discord
mv /etc/hcp-discord /etc/homewren-discord
mv /etc/homewren-discord/alice.hcp-token /etc/homewren-discord/alice.hfcp-token
```

In `alice.json`, `hcp_url` is now `hfcp_url`, and `state` points at the new
folder. `HCP_…` in the environment is now `HOMEWREN_…`. Then install the
program and the unit above. A setting left under its old name stops the
bridge, and it says which.

### When something fails

What the bridge does about failures, so `Restart=always` is a last resort:

- **Homewren down or restarting.** At start the bridge waits for Homewren (backoff
  up to a minute) instead of exiting. While running, requests Homewren doesn't
  answer (refused, reset, timed out) or answers with a 5xx are tried again
  for about 25 s, and then the event waits and is tried again, at most a
  minute apart, for as long as Homewren is away. Discord events queue in order
  behind it (1024 in memory); past that Discord replays them when the
  Gateway session resumes. When Homewren is back the bridge also runs a
  catch-up (below), so messages are recovered even if events were lost
  while the Discord connection stayed up.
- **Discord down or failing.** HFCP messages wait the same way: the event
  cursor doesn't move past a message that failed for a passing reason, so
  a restart replays it. A message Discord refuses for good is marked
  `failed` at home with the reason. If Homewren and Discord both answer and
  one message still fails five times, it is given up and marked `failed`,
  so it can't block the rest.
- **Crashes.** Each post is recorded as pending before it is made. After a
  crash between posting and recording, the bridge finds the post on
  Discord instead of posting again; bot posts also carry a nonce
  (`enforce_nonce`), which Discord deduplicates for a few minutes.
- **Files.** A file that fails to copy for a passing reason is tried three
  times before it becomes `[file not bridged: name]`.
- **Timeouts.** Connecting and TLS take at most 10 s; a Discord request at
  most 2 minutes (headers within 30 s); a Homewren request a minute (uploads
  and downloads 5); the event long-poll its own 30 s plus 20 s.

### Recommended bot setup

- One bot (one application) per bridge, so a leaked token or a ban touches
  one owner, and **Public Bot** off.
- Only the privileged intents it uses: **Message Content**, and
  **Presence** if you want to see who is online. Leave *Server Members* off.
- Least permissions, granted per channel where you can: *View Channels*,
  *Send Messages*, *Read Message History* (catch-up needs it), *Add
  Reactions*, *Attach Files*, *Manage Webhooks* (per-person names), and
  *Manage Messages* only if deletions at home should remove Discord
  people's messages. Never *Administrator*.
- Rotate the bot token (**Reset Token**) and the HFCP token
  (`POST /v1/me/bridges/{id}/token`) if either may have leaked, and back up
  the state directory with the server.

## 4. Start chats: channels and DMs

**From New chat** (spec §10.5), the owner types `discord/` and an ID:

- `discord/<channel id>`, a text channel in a server the bot is in: links
  it as a group portal `#channel` (with its webhook), as `link` below does,
  and opens it. Opening it again opens the same portal.
- `discord/<user id>`, someone who shares a server with the bot: the bot
  opens its DM channel with them (`POST /users/@me/channels`), and a direct
  conversation with `discord/<user id>` opens at home. What the owner
  writes there reaches them from the bot, as written (the bot is the
  owner's voice on Discord); what they write to the bot arrives in that
  conversation.
- Mentions copied from Discord work too (`<#id>`, `<@id>`).
- The bridge creates the portal naming the open request (`"open": "o_…"`),
  so the owner's own chat is never held by their contact rules for
  strangers: they asked for it.
- What can't be opened gets an answer the app shows: an ID nobody has
  (`bridge.not_found`); a person who shares no server with the bot, or a
  channel it can't see (`bridge.not_allowed`: Discord lets a bot DM only
  people in its servers); text that isn't a Discord ID (`bad_request`); a
  Discord that isn't answering (`bridge.unreachable`).

Someone who closed their DMs to server members still gets a portal, but
messages to them fail (`msg.status` `failed`: "doesn't accept direct
messages from the bot"). Discord only says so when the bot posts.

**DMs that start on Discord.** When someone DMs the bot first, the bridge
makes the direct portal as their invitation (`invited_by`), and the owner's
contact rules for `discord` decide (spec §10.4). By default (`strangers:
allow`, since the owner set the bridge up) it is an ordinary conversation;
with `strangers: requests` it waits in Requests until the owner accepts;
with `refuse` it is dropped. A declined DM stays quiet: the sender learns
nothing.

**By chat command.** The owner can also open a direct conversation with the
bridge's own user (`*discord/<owner>`) and write:

- `channels`: the text channels the bot can see, with their ids;
- `link <channel id>`: makes a new conversation `#channel` and starts
  bridging it;
- `unlink <channel id>`: stops bridging (the conversation and its history
  stay at home).

Linking makes a new conversation rather than attaching an existing one, so
nothing said at home before the link ever reaches Discord.

## 5. Other household members in a channel (labelled relay)

The bridge declares `relays_household: true` (spec §10.6), so the owner can
add other household members to their channel portals. The bridge never acts
as them and they need no Discord account: their messages go out through
the channel's webhook **under their own display name**, like the owner's
(or, without Manage Webhooks, from the bot with `**Name**:` in front).
Delivery is reported with `msg.status` as for anyone. Apps warn before
adding someone that from then on what they say there also goes to Discord.
DM portals stay between the owner and one Discord person; if anyone else
from home were in one, the bot would post their messages as `**Name**: …`,
while the owner's go out plain.

## What crosses, and how

| | Discord → HFCP | HFCP → Discord |
|---|---|---|
| Messages | as the bridged user, `txn` `discord:<id>`, `origin.net` `discord`, Discord's timestamp as `sent` | channel: webhook post under the sender's display name (bot post `**Name**: …` without Manage Webhooks); DM: bot post, the owner's plain, anyone else's `**Name**: …` |
| Edits | `PATCH` as the author | webhook/bot edit |
| Deletes | `DELETE` as the author | webhook/bot delete; deleting a Discord person's message at home needs Manage Messages |
| Replies | `reply_to` when the original is bridged | a `> **Name**: quote` line (webhooks can't reply natively) |
| Reactions | Unicode emoji as the reactor; custom emoji are skipped | the bot reacts once per emoji while any household member keeps it |
| Files | downloaded from Discord's CDN, uploaded home (up to `max_file_bytes`) | multipart upload to Discord |
| Mentions | `<@id>` → `@Name`, `<#id>` → `#channel`, custom emoji → `:name:` | nobody is pinged |
| Delivery | | `msg.status` `sent`, or `failed` with the reason ("too large for Discord", closed DMs) |

Discord's rate limits are respected per route (the `X-RateLimit-*` headers,
429 `retry_after`, global limits); HFCP's `rate_limited` is waited out after
`retry_after`. The Gateway heartbeats, notices a dead connection (no ACK),
and resumes the session so nothing said during a blip is lost. Outages of
Homewren or Discord, crashes and failed files are covered under "Running in
production".

### Presence

With the Presence Intent on, the bridge reports Discord people's state to
Homewren (`PUT /v1/bridge/users/{addr}/presence`): online (and "on their
phone" when that's the only place), idle, do not disturb, offline. Only for
people the bridge already knows and who are in a server the bot is in; Homewren
shows it to the household members who share a portal with them. Discord
shows invisible people as offline, so HFCP does too. Activities and custom
statuses are never read. The bridge repeats states every four minutes while
its Discord session is up (Homewren forgets them after ten), and again when
Homewren comes back.

If the intent is off, Discord closes the first connection (4014); the
bridge logs that and connects again without it, five seconds later.

Nothing goes the other way: Discord's lock is red, so Homewren never lets this
bridge know its owner's status (spec §6.12), and the bot itself shows
Discord's default.

### Catch-up

When the bridge may have missed Discord messages, it fetches them with
Discord's REST API and relays them in order, skipping any already
relayed. It does this:

- at every start, and whenever the Gateway starts a new session (Discord
  refused to resume one): a new session replays nothing;
- when Homewren comes back after an outage, or anything had to wait one out:
  if the Gateway's 1024-event queue overflowed and Discord didn't replay
  what it dropped, the messages are fetched instead.

For each portal, channels and DMs alike, it starts where it left off: after
the newest message it relayed from Discord there (or, with none yet, from
when the channel was linked or the DM opened). It brings over the newest
`catchup_max_messages` (default 1000) that are no older than
`catchup_max_age` (default 72 hours). The bridge's own posts don't count.
If either limit left messages out, the bridge says so once, as itself:

> Some Discord messages from 2026-12-12 09:00 UTC to 2026-12-13 18:20 UTC
> weren't brought over (catch-up limit).

In a channel the notice goes into the portal (the bridge's own user joins
it to post). A direct conversation holds only two people, so for a DM it
goes to the owner's chat with the bridge, starting "In the Discord DM with
Name:". The bridge records where the gap ended, so a reconnect doesn't
report it again.

## Tests

```
GOFLAGS=-mod=mod GOPROXY=off go test ./...
```

`discordapi` runs against `fakediscord`, an in-memory Discord (Gateway over
WebSocket plus REST over httptest, with DM channels, guild members,
enforced nonces, time-based snowflakes, error 50007 for people who share
no server with the bot or closed their DMs, and 429s, 5xx and resets on
demand). `TestOpenChatStub` runs the bridge against `fakediscord` and a
small stub of the HFCP API, for open-chat answers and DM portals. With
`DATABASE_URL` set (for example
`postgres://homewren:homewren@localhost:5432/homewren?sslmode=disable`), the other `bridge`
tests build Homewren from `../../homewren` (or `$HOMEWREN_SRC`), make their own database
with `psql`, run Homewren, and check messages, edits, deletes, replies,
reactions and files both ways, labelled relay, the red lock, resume, rate
limits, chat-command linking, open-chat (channels, DMs, errors), DMs from
strangers under the contact rules, and restarts. `outage_test.go` kills
and restarts Homewren (an outage several times the client's retry window, and
a bridge started before Homewren), fails Discord's REST API and CDN, and
crashes the bridge between a post and its mapping. `catchup_test.go`
checks each catch-up trigger (a start, a refused resume, Homewren coming back
after events were lost) and the age and count limits, with messages dated
in the past (`fakediscord.SayAt`), and the notice. `presence_test.go` checks presence
with the intent on and off, and after Homewren restarts. The database is dropped
afterwards. If another Homewren on the machine holds the calls port, set
`HOMEWREN_CALLS=off` for the tests' Homewren.

The bridge conformance suite (`../conformance`) also runs this bridge,
through `cmd/homewren-discord-conformance`: the bridge plus `fakediscord`, with
the suite's remote control in front. It declares `open`, `open_group` and
`labels`; a suite user's direct chat `@<id>` is the bot's DM channel with
them, and the bot's plain posts there are reported with the owner as
`name`. Its one hook into the bridge is `Bridge.Link`
(`bridge/conformance_hook.go`), to link chats the suite creates with
`portal` left on; the others are opened from HFCP like any.

`cmd/fakediscord` runs fake Discords as a separate process with a small
control API, for the load tests in `homewren/tools/loadtest` (see its README).

## Limits

- One owner per bridge: two household members in the same Discord channel
  each need their own bridge (and bot), or one adds the other to their
  portal (labelled relay).
- Group size: an HFCP group holds 50 people by default (`HOMEWREN_GROUP_LIMIT`),
  so a busy channel can run out of room for bridged users; their messages
  then fail and are logged.
- Threads, forum channels, group DMs, stickers (shown as text), embeds,
  polls, voice and custom-emoji reactions are not bridged.
- No backfill of a channel's past messages.
- Catch-up brings back messages only: edits, deletes and reactions made
  while events were missed are not recovered.
- DMs from people with no portal yet can't be caught up. A bot can't list
  its DM channels, and Discord's REST API reads a DM only by its channel
  id, which the bridge learns from the first message's event. If that
  event is missed, the DM shows up when the person writes again (from
  then on). A DM portal that exists is caught up like a channel. (For
  people the bridge already knows from a server, it could open the DM
  channel with each and read it, but that means a request per known
  person on every catch-up, and it isn't done.)
- Catch-up keeps the newest `catchup_max_messages` (default 1000) per
  channel, none older than `catchup_max_age` (default 72 hours); the older
  part of a longer gap is left out, with a notice (see "Catch-up").
- A portal from before this version with nothing relayed from Discord yet
  is caught up from the first start of this version onwards.
- The crash safeguard for webhook posts looks back from five minutes
  before the post and matches on webhook name, text and file count; two
  identical unrelayed posts in that window could be matched the wrong way
  round (both are on Discord once, so nothing is lost or doubled).
- Message mappings are kept for 30 days and at most 10,000 per channel
  (`state.MaxAge`, `state.MaxPerChannel`; about 250 bytes each). An edit,
  delete or reaction on an older message isn't carried, and a reply to one
  arrives without its reference.
- One message that keeps failing for a passing reason while Homewren and
  Discord both answer is given up after five tries and marked `failed`.
- HFCP text longer than 2000 characters is cut for Discord.
