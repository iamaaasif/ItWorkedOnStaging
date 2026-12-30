import { useCallback, useEffect, useRef, useState } from 'react'

// --- types shared with the Go API

export type Env = 'production' | 'staging'
export interface User { id: number; email: string; name: string; role: string; limited: boolean }
export interface Metrics {
  at: string; cpu: number; load1: number; memUsed: number; memTotal: number; diskUsed: number; diskTotal: number
  netIn: number; netOut: number; uptime: number
}
export interface Droplet { id: number; name: string; status: string; memory: number; vcpus: number; region: { slug: string }; size: { price_monthly: number }; networks: { v4: { ip_address: string; type: string }[] | null } }
export interface Server {
  id: string; name: string; protected: boolean; online: boolean; enrolled: boolean; ip: string; seen: number; apps: number
  hello: { version: string; hostname: string; os: string; arch: string; cpus: number; memTotal: number; mode?: string; supported?: boolean; cyberPanel?: boolean }
  metrics: Metrics | null; droplet: Droplet | null; dropletId: number; destroyed: number; outdated: boolean; tags: string[]
}
export interface Service { name: string; desc: string; active: string; sub: string; memory: number; since: string }
export type Kind = 'node' | 'wordpress' | 'php' | 'static'
export interface Spec {
  kind?: Kind; php?: string; public?: string; cron?: { when: string; command: string }[]
  name: string; node: string; repo: string; branch: string; install: string; build: string; start: string
  port: number; healthPath: string; healthSecs: number; memoryMB: number
}
export interface Release { number: number; name: string; jobId: number; commit: string; subject: string; by: string; status: string; error: string; at: number; ms: number }
export interface App {
  id: number; name: string; productId: number; product: string; serverId: string; server: string; environment: Env; spec: Spec
  deployKey: string; live: string; protected: boolean; envPending: boolean; setupError: string; created: number; deleted: number; last: Release | null; tags: string[]
}
export interface AppStatus { state: string; release: string; port: number; node: string; memory: number; since: string; restarts: number; releases: string[] }
export interface Product { id: number; name: string; about: string; apps: App[] }
export interface Job { id: number; kind: string; title: string; appId: number; serverId: string; status: string; error: string; by: string; started: number; finished: number }
export interface JobLine { seq: number; at: number; step: string; line: string; done: boolean; ms: number }
export interface Audit { id: number; at: number; who: string; ip: string; action: string; target: string; detail: string }
export interface Alert { level: string; title: string; text: string; link: string }
export interface Deployment { id: string; cause: string; phase: string; created_at: string; updated_at: string }
export interface DOComponent { name: string; instance_size_slug: string; instance_count: number }
export interface DOHealth { name: string; cpu_usage_percent: number; memory_usage_percent: number; replicas_desired: number; replicas_ready: number; state: string }
export interface ProductLink { productId: number; environment: Env; kind: 'platform' | 'cluster'; ref: string; name: string }
export interface DOApp {
  id: string; health: DOHealth[]
  spec: { name: string; domains: { domain: string }[] | null; services?: DOComponent[]; workers?: DOComponent[]; jobs?: DOComponent[]; databases?: { name: string; cluster_name: string }[] }; live_url: string; region: { slug: string }
  active_deployment: Deployment | null; in_progress_deployment: Deployment | null; pinned_deployment: Deployment | null
}
export interface DODatabase { id: string; name: string; engine: string; version: string; status: string; region: string; size: string; num_nodes: number }
export interface Domain {
  id: number; host: string; serverId: string; server: string; kind: 'app' | 'port' | 'redirect'; appId: number; app: string; port: number
  redirect: string; keepPath: boolean; proxied: boolean; authUser: string; noIndex: boolean; dns: 'auto' | 'manual'
  status: 'pending' | 'active' | 'conflict' | 'failed'; error: string; until: number; certError: string
}
export interface Zone { id: string; name: string; status: string; name_servers: string[] | null }
export interface Zones { connected: boolean; zones: Zone[] | null }
export interface Store { id: number; name: string; kind: string; url: string; keySaved: boolean; used: number }
export interface Keep { last: number; daily: number; weekly: number; monthly: number }
export type Every = 'hourly' | '6h' | 'daily' | 'weekly'
export interface Plan {
  id: number; kind: 'app' | 'docker' | 'db' | 'mail' | 'server' | 'panel'; appId: number; serverId: string; name: string; storeId: number; store: string; every: Every; atHour: number
  keep: Keep; paused: boolean; next: number; last: number; lastOk: number; error: string
}
export interface Point {
  id: number; storeId: number; store: string; kind: 'app' | 'docker' | 'db' | 'mail' | 'server' | 'panel'; appId: number; serverId: string; name: string; why: string; at: number; bytes: number; added: number; env: boolean
  detail: { spec?: Spec; dbs?: { name: string; engine: string }[]; environment?: Env; url?: string; boxes?: string[]; docker?: { version: string; volumes: { name: string }[] | null; dbs: { service: string; names: string[] }[] | null }; own?: { name: string; engine: string; version: string } }
}
export interface Backups { stores: Store[]; plans: Plan[]; points: Point[] }
export interface OwnDB { id: number; serverId: string; server: string; name: string; engine: string }
export interface AppDatabase { id: number; appId: number; app: string; cluster: string; clusterName: string; engine: string; host: string; port: number; name: string; user: string }
export interface MailServer {
  serverId: string; server: string; host: string; status: string; error: string
  relay: { host: string; port: number; user: string; from: string; spf: string }
  domains: { domain: string }[]; boxes: { address: string; quotaMB: number }[]; aliases: { from: string; to: string[] }[]
}
export interface MailStatus {
  services: Service[] | null; queue: { id: string; at: number; bytes: number; from: string; to: string; reason: string }[] | null
  usage: Record<string, number> | null; port25: boolean; trashed: string[] | null
}
export interface MailCheck { what: string; state: 'ok' | 'missing' | 'wrong' | 'unknown'; text: string; type?: string; name?: string; want?: string }
export interface Stack { nginx: boolean; caddy?: boolean; php: string[] | null; mariadb: boolean; redis: boolean }
export interface OpenPort { port: number; program: string }
export interface Security {
  firewall: boolean; sshFrom: string[] | null; web: 'all' | 'cloudflare' | 'none'; also: number[] | null; sshKeysOnly: boolean; autoUpdates: boolean; rebootAt: string
  swapMB: number; timezone: string; hostname: string; sshPort: number; hasKeys: boolean; rules: string[] | null; listening: OpenPort[] | null
}
export interface Guard {
  on: boolean; jails: string[] | null; maxRetry: number; findMins: number; banMins: number; ignore: string[] | null
  state: { name: string; failed: number; total: number; banned: string[] | null; external: boolean }[] | null
}
export interface Survey {
  at: string; panel: string; web: string[] | null; firewall: string; notes: string[] | null; ports: OpenPort[] | null
  sites: { host: string; aliases: string[] | null; server: string; root: string; proxy: string; php: string; wordpress: string; certUntil: number; config: string }[] | null
  apps: { name: string; runner: string; dir: string; start: string; user: string; ports: number[] | null; state: string; memory: number; repo: string; branch: string }[] | null
  databases: { engine: string; name: string; bytes: number }[] | null
  mail: { software: string[] | null; domains: string[] | null; boxes: number } | null
}
export interface DockerContainer { id: string; name: string; service: string; image: string; state: string; health: string; status: string; ports: number[] | null; memory: number }
export interface DockerList { docker: string; compose: boolean; apps: { project: string; dir?: string; containers: DockerContainer[] }[]; others: DockerContainer[] }
export interface RunSpec { dir: string; commands: string[]; after: '' | 'restart' | 'reload'; health: string; healthSecs: number }
export interface RunApp {
  runner: 'pm2' | 'systemd'; home: string; name: string; user: string; dir: string; start: string; state: 'running' | 'starting' | 'stopped' | 'failed'; count: number; reload: boolean
  restarts: number; since: number; memory: number; ports: number[] | null; repo: string; branch: string; logFiles: boolean; logBytes: number; suggest: string[]; spec: RunSpec | null
}
export interface DockerImages { images: { id: string; names: string[]; bytes: number; at: number; used: boolean; keep: string; local: boolean }[]; cache: number }
export interface DockerSpec { project: string; dir: string; files: string[]; versionVar: string; vars: { key: string; value: string }[]; migrate?: string; health?: string; healthSecs: number; script?: string; back?: string }
export interface DockerApp { id: number; serverId: string; server: string; project: string; productId: number; product: string; environment: Env; spec: DockerSpec }
export interface DockerInfo {
  missingServices?: string[] | null
  project: string; dir?: string; containers: DockerContainer[]; version: string; versionConflict?: boolean; suggest: DockerSpec; scripts: string[]; databases: string[]; volumes: string[]; outside: string[]; problem: string
  services: { name: string; image: string; build: boolean }[]; history: { version: string; at: number; seen: boolean }[]
}
export interface CyberStatus { found: boolean; version: string; connected: boolean; since: number }
export interface CyberSite { domain: string; package: string; owner: string; state: string; disk: string; cert: { until: number; public: boolean }; children: CyberSite[] | null }
export interface CyberSites { sites: CyberSite[]; packages: string[]; php: string[] }
export interface CyberBox { address: string; disk?: string }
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
  for (const t of ['metrics', 'server', 'job', 'audit', 'do', 'domain', 'backup'])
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
