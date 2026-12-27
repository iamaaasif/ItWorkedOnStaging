import assert from 'node:assert/strict'
import { test } from 'node:test'
import { appState } from './dockerState.ts'

const api = { id: 'api', name: 'api', service: 'api', image: 'api:1.0', state: 'running', health: '', status: 'Up', ports: null, memory: 0 }
const worker = { ...api, id: 'worker', name: 'worker', service: 'worker', image: 'worker:1.0' }

test('a partial app never gets a green running state', () => {
  assert.deepEqual(appState([api, worker], false, []), ['ok', '2 running'])
  assert.deepEqual(appState([api], false, ['worker']), ['wa', 'Missing containers'])
  assert.deepEqual(appState([api]), ['', '1 running'])
  assert.deepEqual(appState([api, { ...worker, state: 'exited', status: 'Exited (0)' }]), ['wa', '1 of 2 running'])
  assert.equal(appState([api, { ...worker, state: 'created' }])[0], 'wa')
  assert.equal(appState([api, { ...worker, state: 'restarting' }])[0], 'er')
  assert.equal(appState([api, { ...worker, health: 'unhealthy' }])[0], 'er')
  assert.equal(appState([api, { ...worker, health: 'starting' }])[0], 'wa')
  assert.equal(appState([api, worker], true)[0], 'wa')
  assert.deepEqual(appState([]), ['', 'Stopped'])
})
