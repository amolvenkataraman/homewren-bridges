# hcp-matrix: Matrix for HCP

`hcp-matrix` connects an HCP person's Matrix account to HCP. They keep using HCP's own apps. Their Matrix rooms show up as HCP conversations, and nobody needs a Matrix app.

Matrix is a bonus here, not a first-class feature, so the design stays small:

- **One bridge, one owner, one ordinary Matrix account.** Each gateway belongs to one HCP person, its owner (spec §10.1), and runs their Matrix account as a normal client device, like an app would. A household member who wants Matrix runs their own gateway with their own bridge token.
- **No appservice and nothing installed on the homeserver.** It works with the owner's Tuwunel or any homeserver allowed by the rules below.
- **Encryption ends in the gateway.** The account's device holds its own Olm and Megolm keys. hcpd only ever sees plaintext, as with every HCP message.
- **Other household members are labelled, not impersonated.** When the owner adds someone to one of their Matrix group chats in HCP, that person's messages go out through the owner's account as `**Bob**: text` (§10.6).

The gateway is an HCP bridge under spec §10. It uses the event feed, `HCP-Act-As` (as its owner and as `matrix/…` users only), bridged users, portals, `origin`, `txn`, delivery status and open-chat requests. It needs no special path in hcpd.

Licence: AGPL-3.0-or-later. Every Go file carries an SPDX line.

## Architecture

```
 HCP apps ──► hcpd ◄──── §10 Bridges API (plaintext, bridge token) ────► hcp-matrix
 (Linux,      plaintext                                                  │ one client device, the owner's:
  web,        only                                                       │   alice → @alice:home.example (device "HCP gateway")
  Android)                                                               │   Olm/Megolm keys (goolm, pure Go)
                                                                         ▼
                                              Matrix client-server API (/sync, send, redact, media), ciphertext
                                                                         │
                                                         the owner's Tuwunel (or another allowed homeserver)
                                                                         │ federation
                                                                 other Matrix servers (Charlie, Dave…)
```

- **hcpd → Matrix.** The gateway follows hcpd's event feed (`GET /events`, a long-poll from its last `seq`). For a message sent in a portal, it sends a Matrix event as the owner's account: the owner's own messages as theirs, anyone else's labelled. The transaction ID comes from the HCP message ID (`hcp.<m_…>`), or from the feed `seq` for edits and reactions, so a replay never sends twice. It then reports `sent` or `failed` to hcpd (§10.4).
- **Matrix → hcpd.** The account runs `/sync`. Remote people become bridged HCP users `matrix/<localpart>:<server>` (lowercase, no `@`; the exact Matrix ID is their `remote_id` and `remote`, §10.3). Their messages are posted with `HCP-Act-As`, `txn: "mx:<event ID>"`, `origin {net: "matrix", remote_id: <event ID>, remote_from}` and the Matrix timestamp as `sent`.
- **Ordering and safety.** Every change in either direction runs under one mutex. A `/sync` token or feed position is saved only after its batch is handled. A transient error replays the batch, which is safe because every write is keyed by a Matrix event ID, an HCP message ID or a feed `seq`. Because replays are safe, message links and handled markers are saved together with the batch's position (one store write per batch, not per message): a crash in the middle of a batch replays it, and the same transaction IDs make the homeserver and hcpd return the original events.
- **Echoes.** These are recognised without guessing:
  - our device's `unsigned.transaction_id`;
  - the store's event links;
  - `origin.net == "matrix"`;
  - the bridge's device on hcpd messages;
  - recorded expected echoes for edits, deletes and reactions that the gateway itself applied.

### Packages

| Path | What |
|---|---|
| `cmd/hcp-matrix` | Commands: `gen-key`, `register`, `login`, `recovery`, `start-dm`, `run` |
| `internal/gateway` | The core: the account, `/sync` handling (`matrix_in.go`), feed handling (`hcp_in.go`), open-chat and the owner's commands (`owner.go`), encryption provider (`crypto_goolm.go` with `-tags goolm`, `crypto_none.go` otherwise) |
| `internal/hcp` | Standard-library client for hcpd's §10 API |
| `internal/store` | The mapping store: the owner's account, portals, event ↔ message links, reactions, bridged users, feed positions. Migrates stores from the address-range model on load. |
| `internal/format` | HCP spans ↔ Matrix `org.matrix.custom.html` (bold, italic, code, links, mentions), reply-fallback stripping |
| `internal/mxid` | Matrix user ID → HCP address (`matrix/` + the ID without `@`, lowercase); reading what was typed after `matrix/` in New chat |
| `internal/secret` | AES-256-GCM sealing of access tokens; key derivation for the crypto pickle key |
| `internal/fakes` | Test doubles: a fake homeserver (real mautrix clients talk to it, encryption included) and a fake hcpd with §10's one-owner rules |
| `fakehs` | The fake homeserver as a separate process with a control API, for the load tests in `hcp/tools/loadtest` (see its README) |

## Setting up

1. **The owner creates the bridge** in HCP, as themselves: `POST /v1/me/bridges` `{"net": "matrix", "name": "Matrix", "federated": true, "reaches": ["matrix.home.example"]}` → `{bridge, token}` (spec §10.1). The token is shown once; it goes into `HCPM_HCP_TOKEN`. An admin can set one up for them instead: `POST /v1/admin/bridges` `{"owner": "alice", "net": "matrix", …}`. A person has one Matrix bridge at most.
2. **`reaches` names the homeserver where the owner's account lives** (their Tuwunel, or `matrix.org`). It's the owner's statement; hcpd classifies each host against its third-party list. **`matrix.org` is a refused host** (`platforms-e2ee`), so a bridge that reaches it waits with `needs_approval: true` (its token gets `bridge.pending`) until an admin approves it: `PATCH /v1/admin/bridges/{id}` `{"allow_refused": true}`. A bridge an admin creates is approved by that.
3. **Start the gateway** with the token (below). On start it reads `GET /v1/bridge` to learn its owner (`alice`), its own user (`*matrix/alice`) and its device, and declares what it carries with `PATCH /v1/bridge` `{features, relays_household: true}`.
4. **Log in to Matrix**: the owner opens a chat with `*matrix/alice` in their HCP app and sends `login @alice:home.example <password>` (or `help`). The admin can do the same from the command line instead (`hcp-matrix register` or `hcp-matrix login`, below).

## The owner's account

| Way in | How | What's stored |
|---|---|---|
| **Chat command** | The owner sends `login @alice:home.example <password>` to `*matrix/alice`, or `login https://matrix.home.example @alice:home.example <password>` to name the client API (otherwise `HCPM_HOMESERVER`, otherwise the server's `.well-known`). It logs in as a **new** device, "HCP gateway". | The device's access token, sealed. The password is used once and never stored by the gateway; it does stay in the chat's history on the household's server, so the answer asks the owner to delete that message. |
| **New account** on the owner's Tuwunel | `hcp-matrix register` with `HCPM_HOMESERVER` and `HCPM_REGISTRATION_TOKEN`. The localpart is the owner's HCP username, so it becomes `@alice:home.example`. | The access token, sealed. The random password is thrown away. |
| **Existing account**, from the command line | `hcp-matrix login @alice:home.example`, with the password on stdin. | As for the chat command. |

- **Commands** (only from the owner, only in their chat with `*matrix/<owner>`): `help`, `status`, `login …`, `logout`. `logout` logs the device out of Matrix and forgets the account; portals stay and wait for the next login. A command is acted on once (the store remembers its message ID) and only within an hour of being sent, so a feed replayed from an old position never logs in again. hcpd shows the bridge's user only to its owner (§10.1), so nobody else can reach it.
- **Consent is implicit**: the owner set the bridge up (§10.1). There are no grants and no `bridge.link`.
- **Invitations follow the owner's contact rules** (spec §10.4, `invited_by`). The portal is created with the inviting Matrix user as `invited_by`, and hcpd applies the owner's rule for strangers:
  - **allow**: the gateway joins the room;
  - **requests**: the portal is held as a request (`request: "pending"`), shown in the app's Requests. The gateway joins only when hcpd sends `bridge.request` with `accepted: true`;
  - **refused**, or a declined request: the invitation is left unanswered on Matrix. Rejecting it would tell the inviter something, and HCP's rule is that the sender learns nothing.
- **Credentials.** The store holds the access token sealed with AES-256-GCM. The key is `HCPM_SECRET_KEY`, which lives outside the store, and the sealed token is bound to the owner's address, so it can't be moved to another record. Back up the key and the store together. If Matrix signs the device out, the account is paused with a problem note (`status` shows it), and the owner logs in again.
- **Where the account may live.** The homeserver's host and the user ID's server are checked against hcpd's own third-party list (`GET /blocked-hosts`, spec §5.4), every matching entry (the host's and its parents'):
  - a host that isn't listed, or only warned about, is fine;
  - a refused host at level `middleman` (`platforms-e2ee`: one company whose chats are end-to-end encrypted, such as **matrix.org** since list `2026-12-15.1`) is allowed. The owner's rule (2026-12-15): "one company run stuff is allowed if e2ee, orange; if it isn't then red". Its portals are amber in encrypted rooms and red in rooms that aren't (see the lock below). hcpd separately requires an admin's approval for a bridge that reaches it (step 2 above);
  - a refused host at level `compromised` (platforms that can read their chats, such as `discord.com`, and big tech) is refused, and so is an entry whose category the list doesn't describe, or no list at all (fail closed);
  - `HCPM_ALLOWED_HOMESERVERS` can narrow this further, to the household's own server.
- **One device per account.** The gateway is the account's only device once the owner logs out their old Matrix apps.
- **Recovery.** `hcp-matrix recovery` creates cross-signing keys and secret storage and signs the gateway's device. It prints the recovery key once, for the owner to keep offline (mautrix-go's `GenerateAndVerifyWithRecoveryKey`). Server-side key backup is the next step; see the encryption plan below.

## Starting a chat: `matrix/…` in New chat

The owner types a Matrix ID after `matrix/` where they'd type any address (spec §10.5). hcpd sends the gateway a `bridge.open` and waits up to 20 seconds; the gateway answers `POST /v1/bridge/opens/{id}`:

| Typed | Answer |
|---|---|
| `matrix/bob:matrix.org` or `matrix/@bob:matrix.org` | The owner's DM with `@bob:matrix.org`: an existing direct portal with him, or a new room (`trusted_private_chat`, `is_direct`, **encrypted** in a `-tags goolm` build with a crypto store) inviting him, and its direct portal. Bob becomes the bridged user `matrix/bob:matrix.org` with his profile's display name. |
| A user the homeserver doesn't know (`GET /profile` → `M_NOT_FOUND`) | `bridge.not_found` |
| The homeserver can't be reached, or the bridge isn't logged in | `bridge.unreachable` |
| `matrix/#club:matrix.org`, `matrix/!id:matrix.org` (rooms) | `bridge.not_allowed`: "Opening Matrix rooms from HCP isn't supported yet…". Rooms come in by invitation. |
| Anything that isn't a Matrix ID (`matrix/bob`), or the owner's own account | `bad_request` |
| The owner's account may not reach other networks (reach below `open`) | `reach.denied` |

The portal is created with `"open": "<request id>"`, so the owner's rules for strangers don't stop a chat they asked for themselves (a DM started any other way, such as `start-dm`, follows them). A request past its `expires_at` is skipped: the person already had an answer. A homeserver that refuses profile lookups for people who share no room (`M_FORBIDDEN`) doesn't stop the DM; the invitation decides.

## Other household members: labelled relay

The gateway declares `relays_household: true`, so the owner can add other household members to their Matrix group portals (hcpd warns them first). The gateway never acts as them; Matrix sees only the owner's account:

| From Bob in Alice's portal | On Matrix, sent by `@alice:home.example` |
|---|---|
| Text | `body` `Bob: text`, `formatted_body` `<strong>Bob</strong>: text` (his formatting and mentions kept) |
| Edit | `m.replace` whose new content keeps the label |
| Delete | Redaction of the message and its edits |
| File | The file, with `Bob` (or `Bob: caption`) as its caption |
| Reaction, read marker | **Dropped.** A Matrix reaction or receipt can't carry a label, and sending it as Alice's would put it in her name. No delivery status is reported for them (`msg.status` is for messages). |
| Joining or leaving | Nothing on Matrix |

The label is the member's display name in that conversation. Delivery status is reported for Bob's messages as for Alice's. Direct portals stay between the owner and one Matrix person (§10.6).

## How things map

| HCP | Matrix | Notes |
|---|---|---|
| Portal conversation (`remote_id` = room ID) | Room | Created when the owner's account is invited (`POST /bridge/conversations` with the inviter as `invited_by`, then the account joins unless the portal is held as a request), or by `matrix/…` in New chat and `start-dm` (`trusted_private_chat`, `is_direct`). |
| `direct` portal | DM room | Two members, one of them remote, and `is_direct` or no room name. |
| The owner | Their own account (`@alice:home.example`) | Joins and leaves as their HCP membership changes. Their messages from other Matrix apps come in as theirs. |
| Another household member in the owner's portal | Nothing (labelled through the owner's account) | See "labelled relay" above. |
| Remote person | Bridged user `matrix/<local>:<server>` | `remote_id` and `remote` = the exact Matrix ID; display name from their member event or profile. If hcpd already has the Matrix ID under another address (a `~2` one from the move, §10.9), that address is used. |
| Text, spans, mentions | `body` + `formatted_body` (HTML subset), `m.mentions`, matrix.to pills | No HTML ever reaches HCP: it's parsed into spans. |
| Reply (`reply_to`) | `m.relates_to.m.in_reply_to` | Legacy `> ` and `<mx-reply>` fallbacks are stripped. Threads become replies to the thread root. |
| Edit | `m.replace` with `m.new_content` | Each edit's event is remembered, so a delete can redact it too. Edits to file captions aren't sent to Matrix. |
| Delete | Redaction of the message, every edit and every extra file event | A remote moderator's redaction of a remote person's message is applied by the bridge as itself (§10.4, moderation). A redaction of a household member's message isn't mirrored. |
| Reaction | `m.annotation`, removed by redaction | Keys that aren't one grapheme (Matrix allows any text) can't be carried, and are dropped. In encrypted rooms the gateway encrypts its reactions itself (see the encryption plan). |
| Read marker | `m.read` receipt | Both ways. Remote people's receipts move their bridged user's `read_n`. |
| Files | `m.image` / `m.file` / `m.video` / `m.audio` and authenticated media (MSC3916, `/_matrix/client/v1/media`) | Copied both ways. In encrypted rooms, files are AES-CTR encrypted attachments. A caption uses MSC2530 (`body` ≠ `filename`). |
| Title | `m.room.name` | Both ways; no loops. |
| Membership | `m.room.member` | Joins and leaves of remote people add and remove their bridged users, and the portal's servers are re-reported (`PUT …/servers`). |
| Typing, presence | Not bridged | §10 has no typing call for bridges (see below). Presence is sent as offline. |
| Location, emote | Text | `geo:` URI as text; `* ` before emotes. |
| History before joining | Not copied | Follows spec §10.6: bridges see `joined` history. |

## The lock

A Matrix portal's lock is at least **`platform` (yellow, "Another network")**, and it names the Matrix servers in the room. The gateway reports them, with the room's encryption, through `PUT /bridge/conversations/{id}/servers` `{servers: ["home.example", "matrix.org"], encrypted: true}`, and again whenever membership or encryption changes. The owner's own homeserver is always among the servers, joined yet or not. `reaches` lists the homeserver the owner's account lives on (their Tuwunel, or `matrix.org`); rooms name theirs through `servers` (§10.1).

Under spec §10.7, each server and each reached homeserver takes the level of its list entry:

| Server | Encrypted room | Room not encrypted |
|---|---|---|
| Not listed (Tuwunel, a friend's server) | yellow | yellow |
| `platforms-e2ee` (matrix.org, list `2026-12-15.1`) | **amber**: the company sees who talks to whom and when | **red**: the company can read every message |
| Refused at `compromised` (big tech, `discord.com`) | red | red |

`encrypted` is `true` only when the room has `m.room.encryption` (even in a build without encryption, where such rooms aren't bridged in plaintext either). hcpd treats a Matrix portal that hasn't reported `encrypted` as unencrypted (fail closed).

hcpd accepts host names only, so the gateway strips the port from a Matrix server name (`127.0.0.1:18922` → `127.0.0.1`). Two servers on one host with different ports are therefore named once.

## Running it

```sh
# Fetch dependencies once (network needed): mautrix-go and its modules.
go mod download

# Without end-to-end encryption (encrypted rooms are reported, not bridged):
CGO_ENABLED=0 go build -trimpath -o hcp-matrix ./cmd/hcp-matrix          # ~8 MB
# With encryption (goolm: pure Go Olm/Megolm, no libolm, no cgo):
CGO_ENABLED=0 go build -tags goolm -trimpath -o hcp-matrix ./cmd/hcp-matrix   # ~10.5 MB
```

| Variable | Meaning |
|---|---|
| `HCPM_HCP_API` | hcpd's API base, such as `https://chat.home.example/v1` |
| `HCPM_HCP_TOKEN` | The bridge token from `POST /v1/me/bridges` `{net: "matrix", name: "Matrix", federated: true, reaches: [<homeserver>]}` (or an admin's `POST /v1/admin/bridges` with `owner`) |
| `HCPM_SECRET_KEY` | 32 bytes, base64 (`hcp-matrix gen-key`). Seals the stored token. |
| `HCPM_STORE` | State file (default `hcp-matrix-state.json`). Locked while the gateway runs: run CLI account commands while it is stopped (chat commands work while it runs). |
| `HCPM_HOMESERVER` | Client API URL for `register`, `login` and the chat `login` command, such as `http://127.0.0.1:8008` for Tuwunel on the same box. Without it, the chat command finds the server through `.well-known/matrix/client`. |
| `HCPM_REGISTRATION_TOKEN` | For `register` |
| `HCPM_ALLOWED_HOMESERVERS` | Optional comma-separated hosts the account may live on |
| `HCPM_CRYPTO_DB` | Postgres URL for the crypto and room-state stores (`-tags goolm` builds). Unset means no encryption. |
| `HCPM_DEVICE_NAME` | Default `HCP gateway` |
| `HCPM_PREFIX` | No longer used: Matrix people are `matrix/<user>:<server>`. If set, it is ignored with a log line. |

Each variable also accepts a `_FILE` form.

**Moving from the address-range gateway** (one account per linked person, `mx.` usernames). Restart the gateway on the same `HCPM_STORE`, `HCPM_SECRET_KEY` and `HCPM_CRYPTO_DB` once hcpd has moved its bridges to owners (spec §10.9). Nothing needs logging in again: the store still keys the account by the owner's HCP address, so the sealed token and the crypto state load as before. On load, the store renames its cached `mx.…` bridged users to `matrix/<id>` in portal memberships and reactions (the same rename hcpd makes), and drops the grants. Invitations that were waiting for consent are answered on start. Accounts stored for anyone other than the owner stay in the file, unused (a warning names them); they need their own bridges now.

**Tuwunel**, for accounts created by the gateway. Keys checked against Tuwunel's example config on 14 December 2026:

```toml
[global.registration]
enable = true
token_file = "/etc/tuwunel/.reg_token"   # or: token = "…"

[global.federation.keys]
trusted_servers = []                      # never ask matrix.org for keys

[global.encryption]
allow = true                              # default; the gateway decrypts at the boundary
```

No appservice block and no bridges are needed on Tuwunel. If Tuwunel and the gateway share a box, the client API can stay on localhost, with only federation exposed.

### Against a real Tuwunel (14 December 2026)

The gateway was run against **Tuwunel 2.1.0**, the official static build `v2.1.0-release-default-x86_64-v1-linux-gnu-tuwunel.zst` (checksum checked against the release's `SHA256SUMS`). It ran from a temporary folder on 127.0.0.1 only, and was deleted afterwards. `TestRealTuwunel` passed in both setups below, with the real hcpd and a persistent crypto database:

- one server, Alice and Charlie both on it;
- two federating servers, Alice on one and Charlie on the other.

What worked with no changes to the gateway:

- registration by token, through the gateway's interactive-auth handling;
- an invite into an encrypted room, with the portal named from the invite's stripped state;
- Olm and Megolm both ways;
- edits, replies, reactions, encrypted files, read receipts and redactions both ways;
- authenticated media (`/_matrix/client/v1/media`);
- `hcp-matrix recovery` (cross-signing and secret storage upload);
- a gateway restart that kept decrypting and sending with the same keys.

Afterwards the server held only `m.room.encrypted` events from both people, plus Charlie's one `m.reaction` (see the encryption plan).

Config that worked (`-c tuwunel.toml`; environment variables are `TUWUNEL_` plus the key path, for example `TUWUNEL_REGISTRATION__TOKEN`):

```toml
[global]
server_name = "home.test"
database_path = "/path/to/db"

[global.http.listen]          # in 2.1.0 the listener's address and port are in this section
address = ["127.0.0.1"]
port = 18900

[global.registration]
enable = true
token = "…"
grant_admin_to_first_user = false   # default true: the gateway's first account would become admin

[global.federation]
enable = false                      # true for the two-server run

[global.federation.keys]
trusted_servers = []

[global.telemetry.sentry]
enable = false                      # off by default; the default DSN is Tuwunel's own Sentry
```

Quirks and findings:

- **`grant_admin_to_first_user` defaults to true.** On a fresh server, the first account registered (often the gateway's first person) becomes server admin. Set it to false, or register the owner first.
- **Federation on one machine** needed `[global.tls]` (`certs`, `key`, `dual_protocol = true`) with a throwaway CA passed to Tuwunel through `SSL_CERT_FILE`, server names like `127.0.0.1:18921`, and `[global.network.http] ip_range_denylist = []`, since the default list blocks loopback. That is for testing only; a real server keeps the default list.
- **The crypto database belongs to one gateway key.** The pickle key is derived from `HCPM_SECRET_KEY`. A crypto database left over from another key fails to load ("decrypt pickle: bad mac"), and that account stays unloaded with an error in the log. Keep the key and the crypto database together, as with the store.
- **Sentry is compiled in but off.** Tuwunel's default build includes Sentry reporting, disabled by default, and its default DSN points to the Tuwunel project's Sentry. Leave it off, as the config above does explicitly.
- The only warning on startup was about password attempts on a loopback listener having no per-address limit.

## Tests

```sh
go test ./...                                   # unencrypted, fake homeserver and fake hcpd
CGO_ENABLED=0 go test -tags goolm ./...         # adds the end-to-end encryption tests
go test -race ./... && go vet ./...

# Against the real hcpd (built from ../../hcp, or $HCPD_SRC), with a throwaway database per test:
DATABASE_URL=postgres://hcp:hcp@localhost:5432/hcp?sslmode=disable CGO_ENABLED=0 go test -tags goolm ./...

# Against a real, fresh Tuwunel (and optionally a second, federating one):
HCPM_TUWUNEL_URL=http://127.0.0.1:18900 HCPM_TUWUNEL_TOKEN=… [HCPM_TUWUNEL_REMOTE_URL=…] \
HCPM_TEST_CRYPTO_DB=postgres://…/an_empty_db DATABASE_URL=… CGO_ENABLED=0 go test -tags goolm -run TestRealTuwunel ./internal/gateway/
```

The gateway tests run real mautrix clients against `internal/fakes`. Charlie and Dave are remote Matrix people; Alice (the owner, with an account) and Bob (without one) are HCP people. They cover:

- text and formatting both ways;
- edits, reactions, unreactions and redactions both ways, with no echoes;
- replies and read markers;
- files;
- Bob's messages, edits, files and deletes relayed labelled through Alice's account, his reactions dropped;
- a `failed` status while the bridge isn't logged in;
- `matrix/…` in New chat: a DM opened once and reused, `bridge.not_found`, `bad_request`, `bridge.not_allowed` for rooms, `bridge.unreachable` with the homeserver down, expired requests skipped;
- the owner's commands (`help`, `status`, `logout`, `login`), acted on once even when the feed replays;
- invitations left over from the consent model, answered on start;
- a bridged user hcpd already has under another address;
- DMs started from HCP;
- membership and titles;
- replaying both feeds after losing positions, without duplicates;
- an encrypted room in a build without encryption, where nothing is sent in plaintext;
- account rules: matrix.org allowed (amber, like Signal), `discord.com`, big tech and an unknown category refused, a wrong token, the allow list, sealed tokens;
- the room's encryption reported to hcpd with its servers, and again when it changes;
- the real long-polling `Run` loop;
- (`internal/store`) a store from the address-range gateway loading with its account, token and positions, and its `mx.` users renamed.

`TestEncryptedBothWays` (`-tags goolm`) has Charlie on an ordinary encrypting client and Alice's device in the gateway. Charlie's message reaches hcpd as plaintext, Alice's reply and Bob's labelled message reach Charlie decrypted, and the homeserver only ever holds `m.room.encrypted` events.

The fake hcpd follows the real server's §10 rules:

- one owner; `GET`/`PATCH /bridge` with `owner`, `user`, features and `relays_household`;
- act-as only as the owner or `matrix/…` users, and only in the owner's portals; the bridge adds only those;
- the feed: the owner's portals, the chat with `*matrix/<owner>`, and `bridge.open`/`bridge.request`;
- `PUT`/`GET /bridge/users/{addr}` with `matrix/…` addresses (`@` dropped, lowercase) and `remote_id` unique;
- `POST /bridge/opens/{id}`: one answer, `conv` a portal with the owner in it, known error codes, expiry;
- household members added to a portal only when the bridge relays them;
- `conflict.txn` on a reused `txn` with different content;
- `reaches` and `servers` as `network` parties;
- `retry_after`;
- `invited_by` with the strangers rule.

The tests below need `DATABASE_URL`. They build and start the **real hcpd** as a subprocess (with `HCP_CALLS=off`), with its own database, which is dropped afterwards.

- **`TestGatewayEndToEnd`** covers:
  - Alice creating her bridge with `POST /me/bridges`, and the portal as `tier: external` with a yellow `platform` lock naming the servers;
  - formatted text, replies with the Matrix event ID in the delivery status;
  - edits, reactions, read markers, files and deletes both ways, with no echoes;
  - a moderator's redaction;
  - Bob's message relayed labelled;
  - an invitation held as a request and accepted in `/requests`;
  - `POST /conversations` `{target: "matrix/charlie:remote.example"}` opening a DM, and the errors for an unknown user and a room alias;
  - the `status` command in Alice's chat with `*matrix/alice`, which Bob can't open.
- **`TestGatewayEndToEndEncrypted`** (`-tags goolm`) does the same over Megolm, including encrypted attachments and reactions, and checks the homeserver holds no `m.room.message` or `m.reaction`.
- **`TestRealTuwunel`** (`-tags goolm`) runs against a real Tuwunel; see above.

## Encryption plan

| Step | Status |
|---|---|
| Olm/Megolm per account device (mautrix-go `crypto` + `cryptohelper`, goolm) | **Done** and tested against the fake homeserver (`-tags goolm`) |
| Encrypted attachments both ways | **Done** (`crypto/attachment`, pure Go; also used to decrypt in unencrypted builds) |
| Never plaintext into an encrypted room | **Done**: without crypto, sends are refused with a status. With crypto, the room is marked encrypted and its members are loaded before the first send. |
| Persistent crypto and room-state stores | **Done**: `HCPM_CRYPTO_DB`, a Postgres schema, keyed per account. Tested against Postgres and Tuwunel across a gateway restart. |
| Cross-signing and a recovery key | **Done** (`hcp-matrix recovery`). Uploads accepted by Tuwunel 2.1.0. Restoring from the key is untested. |
| Encrypted reactions | **Done**. mautrix-go's `SendMessageEvent` sends `m.reaction` unencrypted even in encrypted rooms, so the reaction key would reach the server in the clear. The gateway encrypts reactions itself and leaves only the target event ID in the cleartext `m.relates_to`, which the server needs for aggregation. Remote clients built on mautrix-go still send theirs in the clear; that is their choice. |
| Server-side key backup (`m.megolm_backup.v1.curve25519-aes-sha2`) | **TODO**: create a backup version on first run, upload sessions, and restore with the recovery key after losing the database |
| Importing an Element key-export file for old history | **TODO**: `OlmMachine.ImportKeys` exists. Add `hcp-matrix import-keys alice file`, and backfill with §10.4 import. |
| Verification UX (SAS with a remote person) | **Later**. Devices are cross-signed by their own account; people who want to verify use their own app against the account. |
| Tuwunel spike | **Done** (14 December 2026): Tuwunel 2.1.0, one server and two federating servers. `/keys/*`, to-device delivery, cross-signing upload, encrypted media and restarts all worked. |

Without `-tags goolm` the binary has no Olm code. An encrypted room still becomes a portal, but incoming encrypted events become a placeholder message ("An encrypted Matrix message…"), and outgoing messages get `failed`.

## Spec §10 changes from this gateway

Applied in hcpd and the spec on 14 December 2026, with tests B15 to B18:

1. **The bridge's own device.** `GET /bridge` and `PATCH /bridge` return `device`. The gateway reads it on start (`Hello`), together with its owner and declared features, and uses it to recognise its own messages in the feed.
2. **A remote ID for outgoing messages.** `POST /bridge/messages/{id}/status` `{status: "sent", remote_id}` stores the Matrix event ID of a message relayed from HCP, so `GET /bridge/messages?remote_id=` also finds the household's messages.
3. **Moderation deletes.** A bridge may delete a bridged user's message in its own portal as itself, without act-as, when the remote network removed it.
4. **Invitations as requests.** `POST /bridge/conversations` takes `invited_by`. hcpd applies the owner's strangers rule, holding the portal as a request (`request: "pending"`, reusing the contact-rules hold) or refusing it with `reach.denied`. The answer reaches the bridge as `bridge.request`.
5. **`reaches` clarified.** For a federated bridge, `reaches` lists the servers its accounts live on; rooms name theirs through `servers`.
6. **A portal's encryption** (15 December 2026). `PUT /bridge/conversations/{id}/servers` also takes `{servers, encrypted}`. A one-company server (`platforms-e2ee`, now including matrix.org) is amber only in a portal reported encrypted, and red otherwise.

Not applied, with reasons:

- **Typing for bridges.** Typing is WebSocket-only and frames carry no act-as. It needs a design of its own across all bridges, not a Matrix-only patch.
- **Attaching an existing conversation** (`PUT /bridge/conversations/{id}/remote`). This changes who can see a household group's history and its lock. It needs the owner's consent flow designed first.
- **Not storing interaction arguments.** The chat `login` command now carries the password through hcpd, as an ordinary message in the owner's chat with the bridge (on the household's own server, like every HCP message). The gateway asks the owner to delete it. A way to send a message that isn't kept (or a secret-input interaction, §11) would remove that step.

## Later: an appservice instead of client accounts

The same gateway could instead register as a Tuwunel appservice:

- an exclusive namespace for local users;
- `/transactions` instead of one `/sync` per account;
- puppets by `user_id`, and devices via MSC4190 or MSC3202.

That would make accounts appear without registration. The cost is that encryption for puppets needs MSC3202, MSC4203 and MSC4190, which Tuwunel has added gradually through 2026, and it needs homeserver admin. The §10 side and the mapping store stay the same. See the research page for the details.
