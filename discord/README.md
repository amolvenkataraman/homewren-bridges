# hcp-discord: a Discord bridge for HCP

Bridges Discord into an HCP household server through the Bridges profile
(spec §10). It runs as a **Discord bot account**, never as a user account:
self-bots break Discord's terms and get accounts banned.

One bridge serves **one owner**: the HCP person it is set up for (spec
§10.1). Every portal is theirs, and the bridge sees nothing else of the
household. Each person who wants Discord at home runs their own bridge with
their own bot.

- Each linked Discord channel is one HCP group conversation (a *portal*).
- Each DM with the bot is one HCP direct conversation between the owner and
  that Discord person.
- Discord people appear at home as bridged users, `Name (Discord)`, with
  addresses like `discord/80351110224678912` (the Discord user ID).
- In a channel, HCP messages go out through a webhook under the sender's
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
4. Switch **Public Bot** off, so only you can add it to servers.
5. **OAuth2 → URL Generator**: scope `bot`; permissions *View Channels*,
   *Send Messages*, *Read Message History*, *Add Reactions*, *Attach Files*,
   *Manage Webhooks* (for per-person names) and, if you want deletions at
   home to remove Discord people's messages too, *Manage Messages*. Open the
   URL and add the bot to your server.
6. In Discord, *Settings → Advanced → Developer Mode* lets you right-click a
   channel or a person and **Copy Channel ID** or **Copy User ID**.

## 2. Register the bridge on the HCP server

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

The answer has `{bridge, token}`. The token (`hcp_bridge_…`) is shown once:
this is `HCP_BRIDGE_TOKEN`. `POST /v1/me/bridges/{id}/token` issues a new
one if it leaks. A person has at most one Discord bridge. Its own user is
`*discord/<owner>` (for Alice, `*discord/alice`), and only the owner can
talk to it. There is nothing to grant: the bridge acts for its owner
because they set it up.

## 3. Configure and run

`discord-bridge.json`:

```json
{
  "hcp_url": "https://chat.home.example/v1",
  "state": "discord-state.json",
  "links": [{"channel": "112233445566778899"}]
}
```

- `hcp_url`: the `api` URL from the server's `/.well-known/hcp`.
- `state`: the mapping table (channels, DMs, messages, users): a snapshot,
  plus `<state>.journal` with the changes since (one synced line each,
  folded into the snapshot once it passes 1 MiB). Both hold webhook tokens,
  so both are mode 0600. Back them up together, with the server.
- `links`: channels to bridge at start (optional: the owner can open them
  from HCP instead). Their portals belong to the owner.
- Optional: `max_file_bytes` (default 10 MiB, Discord's upload limit for
  bots), `webhook_name` (default "HCP bridge").
- Files from before the one-owner model still load: `admins` and a link's
  `owner` are ignored (with a log line), and an old state file is moved to
  the new format on start (`dc.<id>` addresses become `discord/<id>`, as
  the server renamed them; webhooks, portals and message mappings stay).

```
go build -o hcp-discord ./cmd/hcp-discord
HCP_BRIDGE_TOKEN=hcp_bridge_… DISCORD_BOT_TOKEN=… ./hcp-discord -config discord-bridge.json
```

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

| | Discord → HCP | HCP → Discord |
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
429 `retry_after`, global limits); HCP's `rate_limited` is waited out after
`retry_after`. The Gateway heartbeats, notices a dead connection (no ACK),
and resumes the session so nothing said during a blip is lost. A new
session (after a restart or a crash, or when Discord won't resume) replays
nothing, so the bridge then catches up: for each portal it fetches the
messages after the newest one it relayed from Discord (up to 1000 per
channel) and relays them in order, skipping any already relayed.

## Tests

```
GOFLAGS=-mod=mod GOPROXY=off go test ./...
```

`discordapi` runs against `fakediscord`, an in-memory Discord (Gateway over
WebSocket plus REST over httptest, with DM channels, guild members, and
error 50007 for people who share no server with the bot or closed their
DMs). `TestOpenChatStub` runs the bridge against `fakediscord` and a small
stub of the HCP API, for open-chat answers and DM portals. With
`DATABASE_URL` set (for example
`postgres://hcp:hcp@localhost:5432/hcp?sslmode=disable`), the other `bridge`
tests build hcpd from `../../hcp` (or `$HCPD_SRC`), make their own database
with `psql`, run hcpd, and check messages, edits, deletes, replies,
reactions and files both ways, labelled relay, the red lock, resume, rate
limits, chat-command linking, open-chat (channels, DMs, errors), DMs from
strangers under the contact rules, and restarts. The database is dropped
afterwards.

The bridge conformance suite (`../conformance`) also runs this bridge,
through `cmd/hcp-discord-conformance`: the bridge plus `fakediscord`, with
the suite's remote control in front. It declares `open`, `open_group` and
`labels`; a suite user's direct chat `@<id>` is the bot's DM channel with
them, and the bot's plain posts there are reported with the owner as `name`. Its one hook into the bridge is `Bridge.Link`
(`bridge/conformance_hook.go`), to link chats the suite creates with
`portal` left on; the others are opened from HCP like any.

`cmd/fakediscord` runs fake Discords as a separate process with a small
control API, for the load tests in `hcp/tools/loadtest` (see its README).

## Limits

- One owner per bridge: two household members in the same Discord channel
  each need their own bridge (and bot), or one adds the other to their
  portal (labelled relay).
- Group size: an HCP group holds 50 people by default (`HCP_GROUP_LIMIT`),
  so a busy channel can run out of room for bridged users; their messages
  then fail and are logged.
- Threads, forum channels, group DMs, stickers (shown as text), embeds,
  polls, voice and custom-emoji reactions are not bridged.
- No backfill of a channel's past messages.
- After a new session, only new messages are caught up: edits, deletes and
  reactions made while the bridge was down, and DMs from people with no
  portal yet, are not.
- HCP text longer than 2000 characters is cut for Discord.
- The mapping table grows with every bridged message (about 250 bytes
  each, in memory and in the snapshot); there's no pruning yet.
