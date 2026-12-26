# Bridge conformance suite

Checks that a bridge behaves as HFCP spec §10 says, against a real `homewren`.
It starts `homewren` with its own database, sets the bridge up for Alice (its
one owner), starts the bridge under test as a child process, and then plays
both sides: Alice and Bob at home over the HFCP API, and the people on the
other network through the bridge's **remote control** (below).

Licence: AGPL-3.0-or-later. Dependencies: the Go standard library only.

## Run it

```
DATABASE_URL=postgres://homewren:homewren@localhost:5432/homewren?sslmode=disable go test ./... -v
```

With no other settings it runs two targets: `TestConformance` against the
reference bridge (`../loopback`), and `TestConformanceDiscord` against the
Discord bridge with its fake Discord (`../discord/cmd/homewren-discord-conformance`).
It needs `psql` and Go; `homewren` is built from `../../homewren` (or `$HOMEWREN_SRC`,
or taken from `$HOMEWREN_BIN`). Ports come from 19000–19099.

To check another bridge:

| Variable | Meaning | Default |
| --- | --- | --- |
| `BRIDGE_CMD` | the bridge's command line (split on spaces) | the loopback bridge |
| `BRIDGE_NET`, `BRIDGE_NAME` | how it is set up | `loop`, `Loop` |
| `BRIDGE_FEDERATED` | `true` for a federated network | `false` |
| `BRIDGE_REACHES` | comma-separated hosts | none |
| `BRIDGE_FEATURES` | override the features the bridge declares | from `/remote/info` |
| `CONFORMANCE_BRIDGE_BURST`, `CONFORMANCE_BRIDGE_RATE` | Homewren's per-bridge limit (kept small so every bridge meets `rate_limited`) | `40`, `20` |

The suite gives the bridge these environment variables:

- `HOMEWREN_URL`: the API base (`http://127.0.0.1:<port>/v1`);
- `HOMEWREN_BRIDGE_TOKEN`: its token;
- `BRIDGE_STATE_DIR`: a directory that survives its restarts;
- `REMOTE_CONTROL_ADDR`: where to serve the remote control (`127.0.0.1:<port>`).

Alice (an admin) sets the bridge up for herself with `POST /v1/admin/bridges`
`{"owner": "alice", net, name, federated, reaches}`: she is its one owner,
owns every portal, and its own user is `*<net>/alice`. Bob is another
household member, never the owner.

## The remote control

A small JSON-over-HTTP API that stands for the other network's people. A
bridge for a real network serves it from a test build, in front of a fake
of that network (as `homewren-discord-conformance` does with `fakediscord`).
Serve it on the loopback interface only; it has no authentication.

| Request | Meaning |
| --- | --- |
| `GET /remote/info` → `{name, features: [...], unknown_target?}` | what the bridge supports (below). `unknown_target` is text that is well-formed for the network but names nobody (default `unknown-target-1`) |
| `POST /remote/users` `{id, name, account?}` → `{target}` | someone joins the network. `account` is only ever the owner's address (`alice`): this is Alice's own account on the network (only with `act_as`). `target` is the text after `<net>/` that opens a direct chat with them from HFCP |
| `POST /remote/chats` `{id, title, members: [ids], history?: [{from, text}], portal?}` → `{target}` | a group chat with Alice's account in it: the bridge should make a portal for it, and import `history` (`import`). With `"portal": false` the chat is made but the bridge doesn't link it: only opening it from HFCP by its `target` does (`open_group`). `target` is the text after `<net>/` that opens it. (`owner`, sent by older versions, is ignored) |
| `POST /remote/chats/{chat}/members` `{user}`, `DELETE /remote/chats/{chat}/members/{user}` | someone joins or leaves (`members`) |
| `POST /remote/messages` `{chat, from, text, reply_to?, files?: [{name, mime, data}]}` → message | someone writes (`data` is base64) |
| `PATCH /remote/messages/{id}` `{text}`, `DELETE /remote/messages/{id}` | they edit or delete it |
| `PUT` / `DELETE /remote/messages/{id}/reactions/{key}/{user}` | they react, or take it back |
| `GET /remote/chats/{chat}/messages` → `[message]` | everything in the chat as the network sees it, oldest first, including what the bridge posted and deleted messages (`deleted: true`) |
| `POST /remote/fail-next` `{count}` | the network refuses the bridge's next posts (`status`) |

A message is `{id, chat, from, name?, text, reply_to?, files?, edited,
deleted, reactions?: {key: [user ids]}}`. For what the bridge posts on
behalf of someone at home, `from` is `bridge` (or, with `act_as`, for
Alice, her own account) and `name` is the sender's display name, without
any label the network shows in the text (labelled relay).

**Direct chats.** The chat id `@<user id>` (such as `@dave`) is the direct
chat between Alice's account and that user, in every request that takes a
chat (`POST /remote/messages`, `GET /remote/chats/@dave/messages`). It
exists once Alice opened it from HFCP (`open`).

Remote-control ids and the network's ids may differ (Discord snowflakes);
that is why `target` is returned, and the suite opens `<net>/<target>`.

Errors are any status of 300 or more, with a plain-text reason.

## Features and checks

`messages` is always checked; so are registration, the lock, owner
scoping and rate limits. The rest run only when declared, and are skipped otherwise.

| Check | Needs | What it checks |
| --- | --- | --- |
| registration | | the admin sets the bridge up for Alice (`owner`, own user `*<net>/alice`, `GET /bridge` names her); the bridge declares its features (`PATCH /bridge`); its token can't use admin endpoints; usernames with `/` or `*` are refused at sign-up (400 `bad_request`) |
| portal and lock | | a remote chat becomes a portal Alice owns: `tier: external`, `bridges` names the network, the lock is at least `platform` with a `bridge` party, `features` narrowed to the bridge's; Alice's household conversations keep their lock |
| remote messages | `messages` | arrive once, in order, from a bridged user `<net>/…`, with `origin` |
| messages to the remote network | `messages` | arrive once, naming Alice; no echoes come back |
| act as | `act_as` | Alice's own remote account appears as Alice, both ways, without echoes |
| owner scoping | | bridge-agnostic, with the bridge's token: Bob's conversation with Alice and his own aren't in its `/events`, `/sync` or `/conversations`, and are 404 by id; acting as Bob (even in Alice's portal) and as a bridged user outside a portal is 403 `bridge.act_as`; `GET /lookup` is 403 |
| open-chat | `open` (and `open_group`) | `GET /lookup?addr=<net>/<target>` shows `trust: bridge`, the bridge's name, `available`; `POST /conversations {target}` opens a direct portal with that user; messages flow both ways; opening again returns the same conversation; an unknown target is 404 `bridge.not_found`, a network without a bridge 404 `bridge.none`; with Alice's rules for the network at `strangers: requests`, opening a new person still gives a portal that isn't a request (bridges MUST send `open: "<the bridge.open id>"` in the `POST /bridge/conversations` that answers it). With `open_group`: a chat made with `portal: false` and opened by its target becomes a group portal |
| labelled relay | `labels` | the bridge declares `relays_household`; Alice adds Bob to a group portal; Bob's message reaches the network once with `name` = `Bob`, not as Alice's account |
| members | `members` | remote joins and leaves change the portal's members |
| replies | `replies` or `replies_in` | replies keep their target both ways (`replies_in`: only from the network, for networks that can't take replies from a bridge) |
| edits, deletes, reactions | `edit`, `delete`, `reactions` | both ways |
| files | `files` | bytes and names survive both ways |
| status | `status` | `msg.status` `sent`, and `failed` with a reason when the network refuses |
| import | `import` | a chat's earlier messages are imported in order, marked `imported` |
| rate limits | | 60 remote messages in a burst against a small per-bridge limit: none lost, none doubled, in order |
| restart and replay | `restart` | messages sent at home while the bridge is down are relayed once when it's back; a SIGKILL in the middle of traffic both ways loses and doubles nothing |

## Results today

Against the one-owner Homewren:

- `loopback`: all checks pass, `open`, `open_group` and `labels` included.
- `discord` (fake Discord): being moved to the one-owner API (it doesn't
  start yet: it reads `device` from `GET /bridge` as an object, and Homewren
  sends the device id as a string). It will declare `open`, `open_group`
  and `labels`. Not declared:
  `act_as` (Discord has no linked accounts in this bridge), `members`
  (it adds Discord people when they first speak), `status` (the fake
  can't refuse a post for good), `import` (no backfill), `restart` (the
  fake Discord lives in the adapter's memory). Replies are `replies_in`.
