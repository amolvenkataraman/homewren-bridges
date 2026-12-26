#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# run.sh: the phone, as a household uses it, with a mock in the phone
# company's place. See "The phone rig" in ../README.md.
#
#   sudo phone/rig/run.sh                                    the short run
#   sudo … phone/rig/run.sh --all                            everything but the long call
#   sudo … phone/rig/run.sh --long                           one call of ten minutes
#   sudo … phone/rig/run.sh --only 'busy|voicemail'          some of it
#   … --shapes                    and then: is the mock like Telnyx's own client says?
#
# The server is built from ../homewren, next to this repository, or from
# HOMEWREN_SRC. DATABASE_URL names a Postgres where the rig may make a
# database of its own (homewren_rig_…, dropped again); the default is docker
# compose's.
# HOMEWREN_SPEECH_MODEL (docs/03 of the server) also has the voicemail written down.
#
# Everything runs in three network namespaces that have no way out of this
# computer: home (server, bridge, browser), a home router, and the phone
# company (Asterisk, and a web API). So no real number or account can be
# reached, whatever is misconfigured. Root is needed to make them.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
src=${HOMEWREN_SRC:-$here/../../../homewren}
work=${RIG_WORK:-$(mktemp -d /tmp/phone-rig-XXXXXX)}
mkdir -p "$work"
export RIG_WORK=$work

shapes='' args=()
for a in "$@"; do if [ "$a" = --shapes ]; then shapes=1; else args+=("$a"); fi; done
rm -f "$work/wire.jsonl"
[ "$(id -u)" = 0 ] || { echo "run.sh makes network namespaces: run it as root" >&2; exit 2; }
for x in asterisk espeak-ng ffmpeg openssl psql conntrack iptables ip node go; do
  command -v $x >/dev/null || { echo "missing: $x (Ubuntu: apt install asterisk espeak-ng ffmpeg postgresql-client conntrack iptables iproute2)" >&2; exit 2; }
done

# What is tested: the programs a household runs, built from here.
if [ -z "${RIG_NO_BUILD:-}" ]; then
  mkdir -p "$work/bin"
  (cd "$src" && go build -o "$work/bin/homewren" ./cmd/homewren)
  (cd "$here/.." && CGO_ENABLED=0 go build -o "$work/bin/homewren-phone" ./cmd/homewren-phone)
  if [ ! -d "$work/bin/web" ] || [ -n "${RIG_WEB:-}" ]; then
    [ -d "$src/web/node_modules" ] || (cd "$src/web" && npm ci >/dev/null)
    (cd "$src/web" && npx vite build --outDir "$work/bin/web" --emptyOutDir >/dev/null)
  fi
fi

id=$$
H=rig$id-home R=rig$id-router C=rig$id-carrier
relay=
cleanup() {
  for n in $H $R $C; do
    # Only what runs in our own namespaces: these are this run's programs.
    ip netns pids $n 2>/dev/null | xargs -r kill 2>/dev/null || true
  done
  [ -z "$relay" ] || kill $relay 2>/dev/null || true
  sleep 0.5
  for n in $H $R $C; do
    ip netns pids $n 2>/dev/null | xargs -r kill -9 2>/dev/null || true
    ip netns del $n 2>/dev/null || true
    rm -rf "/etc/netns/$n"
  done
}
trap cleanup EXIT INT TERM

for n in $H $R $C; do
  ip netns add $n
  ip -n $n link set lo up
  mkdir -p /etc/netns/$n
  : >/etc/netns/$n/resolv.conf
done
hosts() { # what a name means: the same from both sides, as with real DNS
  printf '127.0.0.1 localhost\n203.0.113.10 sip.telnyx.test api.telnyx.test\n203.0.113.12 media.telnyx.test\n%s\n' "$1"
}
hosts "127.0.0.1 chat.home.test app.home.test phone.home.test" >/etc/netns/$H/hosts
hosts "203.0.113.2 phone.home.test" >/etc/netns/$C/hosts

ip link add h0 netns $H type veth peer name lan netns $R
ip link add c0 netns $C type veth peer name wan netns $R
ip -n $H addr add 192.168.77.2/24 dev h0
ip -n $R addr add 192.168.77.1/24 dev lan
ip -n $R addr add 203.0.113.2/24 dev wan
for a in 10 11 12; do ip -n $C addr add 203.0.113.$a/24 dev c0; done # signalling, sound, files: apart, as at Telnyx
for x in "$H h0" "$R lan" "$R wan" "$C c0"; do ip -n ${x% *} link set ${x#* } up; done
ip -n $H route add default via 192.168.77.1

# A home router: what goes out comes back, for a while; nothing comes in
# that wasn't asked for, except the one forwarded port for webhooks.
r() { ip netns exec $R "$@"; }
r sysctl -qw net.ipv4.ip_forward=1 net.netfilter.nf_conntrack_tcp_loose=0 net.netfilter.nf_conntrack_udp_timeout=30 net.netfilter.nf_conntrack_udp_timeout_stream=60
r iptables -t nat -A POSTROUTING -o wan -j MASQUERADE --random-fully
r iptables -t nat -A PREROUTING -i wan -p tcp --dport 443 -j DNAT --to 192.168.77.2:8444
r iptables -P FORWARD DROP
r iptables -A FORWARD -m conntrack --ctstate INVALID -j DROP
r iptables -A FORWARD -i lan -o wan -j ACCEPT
r iptables -A FORWARD -i wan -o lan -m conntrack --ctstate ESTABLISHED,RELATED,DNAT -j ACCEPT

# The database is outside: one socket leads to it.
rm -f "$work/.s.PGSQL.5432"
node "$here/relay.mjs" "$work/.s.PGSQL.5432" >/dev/null & relay=$!
login=$(printf %s "${DATABASE_URL:-postgres://homewren:homewren@127.0.0.1:5432/homewren}" | sed -E 's#^[a-z]+://([^@]*)@.*#\1#')
export RIG_DB="postgres://$login@/NAME?host=$work"
export RIG_HOME=$H RIG_ROUTER=$R RIG_CARRIER=$C
status=0
ip netns exec $H node "$here/rig.mjs" ${args[@]+"${args[@]}"} || status=$?
[ -z "$shapes" ] || "$here/shapes.sh" "$work/wire.jsonl" || status=1
[ -n "${RIG_KEEP:-}" ] || { [ $status = 0 ] && [ -z "${RIG_NO_BUILD:-}" ] && rm -rf "$work"; } || echo "logs: $work"
exit $status
