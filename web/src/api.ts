import { useCallback, useEffect, useRef, useState } from 'react'

// --- types shared with the Go API

export type Env = 'production' | 'staging'
export interface User { id: number; email: string; name: string; role: string }
export interface Metrics {
  at: string; cpu: number; load1: number; memUsed: number; memTotal: number; diskUsed: number; diskTotal: number
  netIn: number; netOut: number; uptime: number
}
export interface Droplet { id: number; name: string; status: string; memory: number; vcpus: number; region: { slug: string }; size: { price_monthly: number }; networks: { v4: { ip_address: string; type: string }[] | null } }
export interface Server {
  id: string; name: string; protected: boolean; online: boolean; enrolled: boolean; ip: string; seen: number; apps: number
  hello: { version: string; hostname: string; os: string; arch: string; cpus: number; memTotal: number }
  metrics: Metrics | null; droplet: Droplet | null
}
export interface Service { name: string; desc: string; active: string; sub: string; memory: number; since: string }
export interface Spec {
  name: string; node: string; repo: string; branch: string; install: string; build: string; start: string
  port: number; healthPath: string; healthSecs: number; memoryMB: number
}
export interface Release { number: number; name: string; jobId: number; commit: string; subject: string; by: string; status: string; error: string; at: number; ms: number }
export interface App {
  id: number; name: string; productId: number; product: string; serverId: string; server: string; environment: Env; spec: Spec
  deployKey: string; live: string; protected: boolean; envPending: boolean; created: number; deleted: number; last: Release | null
}
export interface AppStatus { state: string; release: string; port: number; node: string; memory: number; since: string; restarts: number; releases: string[] }
export interface Product { id: number; name: string; about: string; apps: App[] }
export interface Job { id: number; kind: string; title: string; appId: number; serverId: string; status: string; error: string; by: string; started: number; finished: number }
export interface JobLine { seq: number; at: number; step: string; line: string; done: boolean; ms: number }
export interface Audit { id: number; at: number; who: string; ip: string; action: string; target: string; detail: string }
export interface Alert { level: string; title: string; text: string; link: string }
export interface Deployment { id: string; cause: string; phase: string; created_at: string; updated_at: string }
export interface DOApp {
  id: string; spec: { name: string }; live_url: string; region: { slug: string }
  active_deployment: Deployment | null; in_progress_deployment: Deployment | null; pinned_deployment: Deployment | null
}
export interface DODatabase { id: string; name: string; engine: string; version: string; status: string; region: string; size: string; num_nodes: number }
export interface DO { connected: boolean; at: number; error: string; droplets: Droplet[] | null; apps: DOApp[] | null; databases: DODatabase[] | null }

// --- requests

export class ApiError extends Error {
  constructor(public status: number, message: string) { super(message) }
}

export async function api<T = unknown>(method: string, path: string, body?: unknown): Promise<T> {
  let res: Response
  try {
    res = await fetch('/api' + path, {
      method,
      headers: body === undefined ? undefined : { 'Content-Type': 'application/json' },
      body: body === undefined ? undefined : body instanceof Blob ? body : JSON.stringify(body),
    })
  } catch {
    throw new ApiError(0, "The panel can't be reached. Check your connection.")
  }
  const text = await res.text()
  let data: any = null
  try { data = text ? JSON.parse(text) : null } catch { /* a proxy's error page */ }
  if (res.status === 401) window.dispatchEvent(new Event('signed-out'))
  if (!res.ok) throw new ApiError(res.status, data?.error ?? `The panel answered ${res.status}.`)
  return data as T
}
export const get = <T,>(path: string) => api<T>('GET', path)
export const post = <T = unknown,>(path: string, body: unknown = {}) => api<T>('POST', path, body)

// --- live events. One connection serves the whole page.

type Listener = (topic: string, data: any) => void
const listeners = new Set<Listener>()
let source: EventSource | null = null

export function connectLive(onState: (up: boolean) => void) {
  source?.close()
  const es = (source = new EventSource('/api/live'))
  let first = true
  es.addEventListener('ready', () => {
    onState(true)
    if (!first) listeners.forEach((l) => l('reconnected', null)) // we may have missed something
    first = false
  })
  es.onerror = () => {
    onState(false)
    if (es.readyState === EventSource.CLOSED) get('/overview').catch(() => {}) // notices an ended session
  }
  for (const t of ['metrics', 'server', 'job', 'audit', 'do'])
    es.addEventListener(t, (e) => listeners.forEach((l) => l(t, JSON.parse((e as MessageEvent).data))))
  return () => es.close()
}

export function useLive(fn: Listener) {
  const ref = useRef(fn)
  ref.current = fn
  useEffect(() => {
    const l: Listener = (t, d) => ref.current(t, d)
    listeners.add(l)
    return () => { listeners.delete(l) }
  }, [])
}

/** Loads a path, and again whenever one of the live topics fires. */
export function useData<T>(path: string | null, topics: string[] = []) {
  const [data, setData] = useState<T | null>(null)
  const [error, setError] = useState('')
  const seq = useRef(0)
  const timer = useRef(0)
  const load = useCallback(async () => {
    if (!path) return
    const n = ++seq.current
    try {
      const d = await get<T>(path)
      if (n === seq.current) { setData(d); setError('') }
    } catch (e) {
      if (n === seq.current) setError((e as Error).message)
    }
  }, [path])
  useEffect(() => {
    setData(null); setError(''); load()
    return () => { seq.current++; clearTimeout(timer.current) }
  }, [load])
  useLive((t) => {
    if (t !== 'reconnected' && !topics.includes(t)) return
    clearTimeout(timer.current)
    timer.current = window.setTimeout(load, 150) // several events often come together
  })
  return { data, error, reload: load, setData }
}

// --- routing

export function go(path: string) {
  history.pushState(null, '', path)
  window.dispatchEvent(new Event('route'))
  window.scrollTo(0, 0)
}
export function usePath() {
  const [p, set] = useState(location.pathname)
  useEffect(() => {
    const f = () => set(location.pathname)
    window.addEventListener('popstate', f)
    window.addEventListener('route', f)
    return () => { window.removeEventListener('popstate', f); window.removeEventListener('route', f) }
  }, [])
  return p
}

// --- words

export function bytes(n: number) {
  if (n < 1024) return `${Math.round(n)} B`
  const u = ['KB', 'MB', 'GB', 'TB']
  let i = -1
  do { n /= 1024; i++ } while (n >= 1024 && i < u.length - 1)
  return `${n >= 100 ? Math.round(n) : n.toFixed(1)} ${u[i]}`
}
export const pct = (a: number, b: number) => (b ? Math.round((100 * a) / b) : 0)
export function ago(t: number | string) {
  const at = typeof t === 'number' ? t : Date.parse(t) / 1000
  if (!at || Number.isNaN(at)) return 'never'
  const s = Math.max(0, Date.now() / 1000 - at)
  if (s < 60) return 'just now'
  if (s < 3600) return `${Math.floor(s / 60)} min ago`
  if (s < 86400) return `${Math.floor(s / 3600)} h ago`
  if (s < 86400 * 14) return `${Math.floor(s / 86400)} d ago`
  return new Date(at * 1000).toLocaleDateString(undefined, { day: 'numeric', month: 'short', year: 'numeric' })
}
export function span(s: number) {
  if (s < 3600) return `${Math.floor(s / 60)} min`
  if (s < 86400) return `${Math.floor(s / 3600)} h`
  return `${Math.floor(s / 86400)} days`
}
export const when = (t: number) => new Date(t * 1000).toLocaleString(undefined, { day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit' })
