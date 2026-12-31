const SYSTEM = new Set(['bin', 'boot', 'cdrom', 'dev', 'etc', 'lib', 'lib32', 'lib64', 'libx32', 'lost+found', 'media', 'proc', 'root', 'run', 'sbin', 'snap', 'sys', 'tmp', 'usr', 'var'])
const SYSTEM_FILE = /^(\.|swap|vmlinuz|initrd|(bin|lib|sbin)\.usr-is-merged$)/

/** Leaves out what belongs to Ubuntu itself. Folders that someone added stay. */
export function withoutSystem<T extends { name: string }>(dir: string, entries: T[]): T[] {
  if (dir === '/var') return entries.filter((e) => e.name === 'www')
  if (dir !== '/') return entries
  return entries.filter((e) => !SYSTEM.has(e.name) && !SYSTEM_FILE.test(e.name))
}
