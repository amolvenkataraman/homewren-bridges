# homewren-loopback: the reference bridge

A complete HFCP bridge (spec §10) to **Loop**, an imaginary network that
lives inside the bridge's own process. It needs no account, no company and
no network, so every part of the Bridges profile can be run, tested and
read in one sitting. If you are writing a bridge, start here.

Licence: AGPL-3.0-or-later. Dependencies: the Go standard library only.

## Files

| File | What it shows |
| --- | --- |
| `network.go` | Loop: accounts, group and direct chats, messages, replies, files, edits, deletes, reactions. What *people* do there is logged for the bridge to read after a cursor; what *the bridge* does is not (no echoes). A nonce makes the bridge's posts idempotent. |
| `bridge.go` | The bridge: two loops, each reading a stream after a stored cursor. **Loop → HFCP**: bridged users (`PUT /bridge/users`), portals (`POST /bridge/conversations`), backfill (`/import`), sends with `HFCP-Act-As`, `txn` from the remote id and `origin`. **HFCP → Loop**: relays messages, edits, deletes and reactions (other household members' labelled with their names), reports `msg.status` with the remote id, and answers `bridge.open` (open-chat). |
| `hfcp.go` | A small HFCP client: bearer token, `HFCP-Act-As`, uploads, downloads only from the HFCP server, retries on `rate_limited`. |
| `control.go` | Loop's *remote control*: an HTTP API that plays the people on Loop. It is the protocol of the conformance suite (`../conformance`). |
| `cmd/homewren-loopback` | The program. |

## The ideas worth copying

- **Connect in, follow cursors.** The server never calls the bridge. The
  bridge reads `GET /events` after its stored `seq`, and the remote network
  after its own cursor, saving each after handling.
- **Every write is idempotent**, so a crash anywhere is repaired by reading
  the same events again: sends into HFCP use `txn: "loop:<remote id>"`,
  posts into Loop carry the HFCP message id as a nonce, and edits, deletes
  and reactions are naturally repeatable.
- **No mapping tables.** The server keeps every portal's and message's
  `remote_id` (`GET /bridge/conversations?remote_id=`,
  `GET /bridge/messages?conv=&remote_id=`); reporting `"sent"` with the
  remote id makes the server remember messages that went *out* too. The
  bridge stores two numbers.
- **One owner.** The bridge works for one person, its owner (`owner` in
  `GET /bridge`). It mirrors the owner's chats on Loop, acts as the owner
  and as Loop's people, and sees nothing else of the household. Its own
  user is `*loop/<owner>`.
- **Addresses.** Everyone on Loop is the bridged user `loop/<id>`; in a
  URL path the address is escaped (`url.PathEscape`, `loop%2Fcharlie`).
  The owner's own Loop account (`account` on a Loop user) is shown at
  home as the owner.
- **Echoes.** A message carrying the bridge's device (`from.device`), or
  `origin.net` of its network, is the bridge's own and is never relayed
  back.
- **Open-chat.** The owner types `loop/charlie` (a person: the direct chat
  `@charlie`) or `loop/picnic` (a group chat: the owner's account joins
  it) in New chat. The server sends the bridge `bridge.open`; it opens
  the portal, naming the request (`"open": "o_…"` in
  `POST /bridge/conversations`, which every bridge must send: the owner
  asked, so their rules for strangers don't hold it as a request), and
  answers `POST /bridge/opens/{id}` with the conversation, or
  `bridge.not_found`.
- **Labelled relay.** The bridge declares `relays_household: true`, so the
  owner can add others at home to a group portal. It never acts as them:
  their messages go to Loop from the bridge, labelled with their name.
- **The household is protected by the server**, not by the bridge: bridged
  users see history as `joined`, portals carry a lock that names the
  network, and the bridge can only act in its own portals.

## Run it

Create it as its owner (or an admin for them, with `POST /v1/admin/bridges`
and `"owner": "alice"`):

```
POST /v1/me/bridges
{"net": "loop", "name": "Loop", "federated": false, "reaches": []}
```

Then:

```
HOMEWREN_URL=https://chat.home.example/v1 HOMEWREN_BRIDGE_TOKEN=hfcp_bridge_… \
BRIDGE_STATE_DIR=./loopback-state REMOTE_CONTROL_ADDR=127.0.0.1:19090 \
go run ./cmd/homewren-loopback
```

`HOMEWREN_URL` must be `https` (plain `http` only to this machine, for
testing). `BRIDGE_STATE_DIR` holds `bridge.json` (the two cursors) and
`loop.json` (Loop itself), mode 0600. With `REMOTE_CONTROL_ADDR` set (a
loopback address only), you can play Loop's people with `curl`, as
described in `../conformance/README.md`, for example:

```
curl -X POST 127.0.0.1:19090/remote/users -d '{"id":"charlie","name":"Charlie"}'
curl -X POST 127.0.0.1:19090/remote/chats -d '{"id":"picnic","title":"Picnic","members":["charlie"]}'
curl -X POST 127.0.0.1:19090/remote/messages -d '{"chat":"picnic","from":"charlie","text":"Bring the blue blanket"}'
curl -X POST 127.0.0.1:19090/remote/messages -d '{"chat":"@charlie","from":"charlie","text":"Just between us"}'
```

## Limits (on purpose)

- Replies inside a backfilled batch are dropped.
- No invitations: a chat the owner's account is in is a portal at once,
  so the bridge never sends `invited_by` and never gets `bridge.request`.
- A Loop message deleted *at home* stays on Loop: the server purges a
  deleted message, origin included, so the bridge can't name it. Apps
  already say a remote copy may remain (spec §10.6).

## Test

`go test ./...` tests Loop on its own. The bridge is tested end to end by
the conformance suite: `cd ../conformance && go test ./...` (needs
`DATABASE_URL`).
