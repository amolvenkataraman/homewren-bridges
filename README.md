# Homewren bridges

Bridges connect an HFCP household server to other networks through the
Bridges profile (spec §10). Each is a separate program with its own folder
and Go module, serves one owner, and only talks to the server over its API.

| Folder | What |
| --- | --- |
| [`phone`](phone/README.md) | Real phone numbers (Canada and US) at Telnyx, Twilio, VoIP.ms or another SIP provider: calls, voicemail and texts |
| [`discord`](discord/README.md) | Discord, through your own bot |
| [`loopback`](loopback/README.md) | The reference bridge, to an imaginary network: start here to write one |
| [`conformance`](conformance/README.md) | Checks that a bridge behaves as the spec says |
| `bots/lists` | A small bot, as an example |

Matrix is not here any more: it is built into the server (spec §10.10,
`homewren bridge matrix` to run it apart). The old gateway is in this
repository's history.

Licence: AGPL-3.0-or-later.
