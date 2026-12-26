// SPDX-License-Identifier: AGPL-3.0-or-later
//
// relay.mjs: the database for the rig's closed-off network: a Unix socket
// that leads to DATABASE_URL's server, and nowhere else.
import net from 'node:net'

const u = new URL((process.env.DATABASE_URL || 'postgres://homewren:homewren@127.0.0.1:5432/homewren').replace('@/', '@localhost/'))
const dir = u.searchParams.get('host') // already a socket
const port = Number(u.searchParams.get('port') || u.port || 5432)
const to = dir?.startsWith('/') ? { path: `${dir}/.s.PGSQL.${port}` } : { host: u.hostname, port }
net.createServer((c) => {
  const d = net.connect(to)
  for (const [a, b] of [[c, d], [d, c]]) a.on('error', () => {}).on('close', () => b.destroy()).pipe(b)
}).listen(process.argv[2], () => console.log('ready'))
