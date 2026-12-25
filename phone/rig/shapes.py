# SPDX-License-Identifier: AGPL-3.0-or-later
"""Reads what the mock said in the last run (wire.jsonl) with Telnyx's own
Python client: every answer and webhook must fit its types, strictly, and its
own signature check must accept the good webhooks and refuse the bad ones.
So the mock isn't only our idea of Telnyx. See shapes.sh.
"""
import json
import sys
from unittest import mock

import pydantic
import telnyx
from telnyx import types as T
from telnyx.types.detail_record_list_response import MessageDetailRecord
from telnyx.types.messaging_error_0b38e7044b import MessagingError0b38e7044b as MessagingError
from telnyx.types.webhook_delivery import WebhookDelivery

# Wide unions in the client accept anything that fits none of their members;
# these are the members meant.
MESSAGES = {"POST": T.MessageSendResponse, "GET": T.MessageRetrieveResponse}
EVENTS = {
    "message.received": T.InboundMessageWebhookEvent,
    "message.sent": T.DeliveryUpdateWebhookEvent,
    "message.finalized": T.DeliveryUpdateWebhookEvent,
}
wrong, unknown, seen = [], set(), {}


def fits(name, model, value):
    seen[name] = seen.get(name, 0) + 1
    try:
        got = model.model_validate_json(json.dumps(value), strict=True)
    except pydantic.ValidationError as e:
        wrong.append(f"{name}: {e}")
        return
    extras(name, got)


def extras(name, m):
    """Fields the client has no word for: allowed, but worth knowing."""
    for k in m.model_extra or {}:
        unknown.add(f"{name}: {k}")
    for v in m.__dict__.values():
        for x in v if isinstance(v, list) else [v]:
            if isinstance(x, pydantic.BaseModel):
                extras(name, x)


for line in open(sys.argv[1]):
    w = json.loads(line)
    if "webhook" in w:
        client = telnyx.Telnyx(api_key="none", public_key=w["key"])
        with mock.patch("time.time", return_value=w["at"]):
            try:
                client.webhooks.unwrap(w["webhook"], headers=w["headers"])
                good = True
            except (ValueError, telnyx.TelnyxError):
                good = False
        if good == w["bad"]:
            wrong.append(f"a webhook that is {'bad' if good else 'good'} was {'accepted' if good else 'refused'}")
        seen["signatures"] = seen.get("signatures", 0) + 1
        e = json.loads(w["webhook"])
        fits(e["data"]["event_type"], EVENTS[e["data"]["event_type"]], e)
        continue
    method, path = w["asked"].split()
    if w["status"] >= 400:
        for e in w["body"]["errors"]:
            fits("error", MessagingError, e)
    elif path.startswith("/v2/messages"):
        fits(f"{method} /messages", MESSAGES[method], w["body"])
    elif path == "/v2/detail_records":
        for r in w["body"]["data"]:
            fits("detail record", MessageDetailRecord, r)
    elif path == "/v2/webhook_deliveries":
        for r in w["body"]["data"]:
            fits("webhook delivery", WebhookDelivery, r)

for x in sorted(unknown):
    print("the client has no word for", x)
for x in wrong[:20]:
    print("WRONG", x)
print(f"telnyx {telnyx.__version__}:", ", ".join(f"{n} {k}" for k, n in seen.items()), "fit" if not wrong else f"; {len(wrong)} don't")
sys.exit(bool(wrong) or not seen)
