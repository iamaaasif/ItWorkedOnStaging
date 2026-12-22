import assert from 'node:assert/strict'
import { test } from 'node:test'
import { readPM2 } from './pm2.ts'

test('a usual ecosystem file', () => {
  const [a, b, c] = readPM2(`
    const path = require('path') // not looked at
    module.exports = {
      apps: [{
        name: 'Dakly API', script: "./dist/server.js", args: ['--port', 80, "it's"], instances: 'max', exec_mode: 'cluster',
        node_args: '--max-old-space-size=512', max_memory_restart: '1.5G', cwd: '/var/www/dakly',
        env: { NODE_ENV: 'development', PORT: 3000, DEBUG: true, HOME: process.env.HOME || '/x', "A-B": \`line \${1}\`, URL: 'https://x/?a=1,2' },
        env_production: { NODE_ENV: 'production' }, /* a comment, with } in it */
        env_staging: { NODE_ENV: 'staging', FLAG: 'a\\nb' },
      }, { name: 'worker', script: 'npm', args: 'run worker', ...shared, max_memory_restart: 200000000 },
      { script: 'job.py', interpreter: 'python3' }],
      deploy: { production: { user: 'node', ref: 'origin/master' } },
    };`)
  assert.equal(a.name, 'dakly-api')
  assert.equal(a.start, `node --max-old-space-size=512 ./dist/server.js --port 80 'it'\\''s'`)
  assert.equal(a.memoryMB, 1536)
  assert.deepEqual(a.env, { NODE_ENV: 'production', DEBUG: 'true', URL: 'https://x/?a=1,2' })
  assert.deepEqual(a.staging, { NODE_ENV: 'staging', DEBUG: 'true', URL: 'https://x/?a=1,2', FLAG: 'a\nb' })
  assert.ok(['HOME', 'A-B', 'instances', '/var/www/dakly', 'PORT'].every((w) => a.notes.some((n) => n.includes(w))), a.notes.join('\n'))
  assert.deepEqual([b.start, b.memoryMB, c.name, c.start], ['npm run worker', 191, 'job', 'python3 job.py'])
})

test('JSON, a single app and junk', () => {
  assert.equal(readPM2('{"apps":[{"name":"x","script":"index.js"}]}')[0].start, 'node index.js')
  assert.equal(readPM2('export default { name: "y", script: "yarn", args: "start" }')[0].start, 'yarn start')
  for (const bad of ['', 'hello', 'module.exports = {', 'module.exports = { apps: [', 'module.exports = require("./x")', '{"apps":[]}', "{a:'", '[[[[', '{,}'])
    assert.throws(() => readPM2(bad), Error, bad)
})
