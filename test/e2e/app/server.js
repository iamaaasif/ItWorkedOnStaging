const http = require('node:http')
const v = require('./dist/version.json')
if (process.env.CRASH) { console.error('boom on purpose'); process.exit(1) }
http.createServer((q, r) => {
  if (q.url === '/health') return r.end('ok')
  r.end(JSON.stringify({ version: v.version, port: process.env.PORT, greeting: process.env.GREETING, token: process.env.API_TOKEN, uid: process.getuid() }))
}).listen(process.env.PORT, process.env.HOST, () => console.log('listening, version', v.version))
