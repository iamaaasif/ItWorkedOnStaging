// A stand-in for an app that comes as images. BROKEN=1 never gets healthy.
const http = require('http'), fs = require('fs')
const version = process.env.VERSION, broken = process.env.BROKEN === '1'
console.log(`${process.env.ROLE || 'api'} ${version} started`)
if (process.env.CRASH) { console.log('CRASH is set'); process.exit(3) }
http.createServer((req, res) => {
  if (req.url === '/health' && broken) { res.statusCode = 503; return res.end('broken') }
  if (req.url === '/note' && req.method === 'POST') { fs.appendFileSync('/data/notes', 'note\n'); return res.end('ok') }
  const notes = fs.existsSync('/data/notes') ? fs.readFileSync('/data/notes', 'utf8').split('\n').length - 1 : 0
  res.end(JSON.stringify({ version, greeting: process.env.GREETING, notes }))
}).listen(4000)
process.on('SIGTERM', () => process.exit(0))
