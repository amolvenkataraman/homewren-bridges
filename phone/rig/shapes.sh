#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# shapes.sh wire.jsonl: checks the mock against Telnyx's own published
# client (from PyPI, into a folder of its own). See shapes.py.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
venv=${RIG_VENV:-${XDG_CACHE_HOME:-$HOME/.cache}/phone-rig-telnyx}
[ -x "$venv/bin/python" ] || python3 -m venv "$venv"
"$venv/bin/python" -c 'import telnyx, nacl' 2>/dev/null || "$venv/bin/pip" install -q 'telnyx[webhooks]==4.195.0'
exec "$venv/bin/python" "$here/shapes.py" "$1"
