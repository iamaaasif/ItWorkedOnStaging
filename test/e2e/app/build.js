// Fails if the build can see the deploy key or write outside its own folder.
const fs = require('node:fs')
for (const f of ['/var/lib/iwos-agent/apps/demo/deploy_key', '/etc/shadow']) {
  try { fs.readFileSync(f); throw new Error('sandbox is open: could read ' + f) } catch (e) { if (!['EACCES', 'ENOENT'].includes(e.code)) throw e }
}
try { fs.writeFileSync('/srv/iwos/apps/demo/x', ''); throw new Error('sandbox is open: could write') } catch (e) { if (!['EACCES', 'EROFS'].includes(e.code)) throw e }
fs.mkdirSync('dist', { recursive: true })
fs.writeFileSync('dist/version.json', JSON.stringify({ version: require('./package.json').version }))
console.log('built')
