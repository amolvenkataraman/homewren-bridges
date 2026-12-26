# lists: a shopping-list bot for HFCP

A household bot (spec §11) that keeps one shopping list per conversation.
It talks only to your own HFCP server: no other host, no cloud service, no
AI. Its `reaches` is empty, so a conversation it joins keeps its lock
(the lock sheet lists it as a `local` party).

Licence: AGPL-3.0-or-later. Dependencies: the Go standard library only.

## What it does

- Commands, offered by the apps when someone types `/`:
  - `/add item [qty]` puts something on the list (adding it again raises
    the quantity);
  - `/list` shows the list, with a "Got …" button for each of the first ten
    things; pressing one takes it off and updates the same message;
  - `/done item` takes something off;
  - `/clear` empties the list.
- Mentions: `@lists add 2 eggs`, `@lists list`, `@lists done eggs`. It
  answers as a reply. With the default `reads: "mentions"` it never sees
  anything else said in a group.
- It says hello, with these instructions, when someone adds it.

## Run it

1. Make the bot (any person on the server can, unless the admin restricted
   it). In the API, as yourself:

   ```
   POST /v1/bots
   {"username": "lists", "display_name": "Lists", "about": "The family shopping list"}
   ```

   The answer has `{bot, token}`. The token (`hfcp_bot_…`) is shown once.
   `POST /v1/bots/lists/token` issues a new one if it leaks.

2. Start it on any machine in the house:

   ```
   HOMEWREN_URL=https://chat.home.example/v1 \
   HOMEWREN_BOT_TOKEN=hfcp_bot_… \
   LISTS_STATE=/var/lib/homewren-lists/lists.json \
   go run .
   ```

   - `HOMEWREN_URL` is the `api` URL from the server's `/.well-known/hfcp`. It
     must be `https` (plain `http` only to this machine, for testing).
   - `LISTS_STATE` (default `lists.json`) holds the lists and the bot's
     place in the event feed, written mode 0600. Back it up if the lists
     matter to you.

3. Add `lists` to a conversation (you own it, so you can; make it `public`
   with `PATCH /v1/bots/lists {"public": true}` if others should be able to
   as well).

## How it is built

About 500 lines, meant to be read as an example:

- `hfcp.go`: a small HTTP client: bearer token, JSON, and on
  `rate_limited` it waits `retry_after` and sends the same request again.
- `bot.go`: declares its commands with `PUT /bots/{addr}/commands`, then
  follows `GET /events` (long-poll) after its stored cursor. It answers
  `interaction.new` with `POST /interactions/{id}/respond`, and mentions
  with an ordinary reply.
- `lists.go`: the lists and the cursor, in one JSON file written atomically.

A restart is safe: the cursor is saved after each batch, and every answer is
idempotent (an interaction's answer uses its id as `txn`, which is the
server's default; a reply to a mention uses `re:<message id>`), so events
replayed after a crash never produce a second answer.

## Test

```
DATABASE_URL=postgres://homewren:homewren@localhost:5432/homewren?sslmode=disable go test ./...
```

The end-to-end test builds `homewren` from `../../../homewren` (or `$HOMEWREN_SRC`),
runs it on a port in 19000–19099 against a database it creates and drops,
and drives the bot as Alice and Bob would: commands, a mention, buttons,
and a restart.
