import type { DockerContainer } from './api'

export function tone(c: DockerContainer): 'ok' | 'wa' | 'er' | '' {
  if (c.state === 'running') return c.health === 'unhealthy' ? 'er' : c.health === 'starting' ? 'wa' : 'ok'
  if (c.state === 'restarting' || c.state === 'dead') return 'er'
  return c.state === 'exited' && !c.status.startsWith('Exited (0)') ? 'er' : ''
}

export function appState(l: DockerContainer[], mixed = false, missing?: string[] | null): ['ok' | 'wa' | 'er' | '', string] {
  const bad = l.filter((c) => tone(c) === 'er')
  const up = l.filter((c) => c.state === 'running').length
  if (bad.length) return ['er', bad.length === 1 ? `${bad[0].service || bad[0].name} has a problem` : `${bad.length} containers have a problem`]
  if (!up) return ['', 'Stopped']
  if (mixed) return ['wa', 'Mixed versions']
  if (missing?.length) return ['wa', 'Missing containers']
  if (up < l.length) return ['wa', `${up} of ${l.length} running`]
  return [l.some((c) => tone(c) === 'wa') ? 'wa' : missing ? 'ok' : '', `${up} running`]
}
