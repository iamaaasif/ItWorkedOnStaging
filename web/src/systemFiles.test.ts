import assert from 'node:assert/strict'
import test from 'node:test'
import { withoutSystem } from './systemFiles.ts'

const left = (dir: string, names: string) => withoutSystem(dir, names.split(' ').map((name) => ({ name }))).map((e) => e.name).join(' ')

test('only what someone added is listed', () => {
  assert.equal(left('/', 'bin bin.usr-is-merged boot data dev etc home lib lib32 lib64 libx32 lost+found media mnt opt proc root run sbin snap srv sys tmp usr var swapfile swapfile2 swap.img vmlinuz.old initrd.img .dockerenv backup.sql'), 'data home mnt opt srv backup.sql')
  assert.equal(left('/var', 'backups cache lib log www'), 'www')
})

test('the same names deeper down are kept', () => {
  assert.equal(left('/home/shop', 'bin lib tmp var .env'), 'bin lib tmp var .env')
  assert.equal(left('/etc', 'nginx .pwd.lock'), 'nginx .pwd.lock')
})
