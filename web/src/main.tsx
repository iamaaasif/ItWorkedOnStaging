import '@fontsource-variable/inter/wght.css'
import '@fontsource-variable/jetbrains-mono/wght.css'
import { Component, StrictMode, useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import { createRoot } from 'react-dom/client'
import { connectLive, get, go, post, useData, useLive, usePath, type App as AppT, type DO, type Product, type Server, type User } from './api'
import { AppPage, Apps, NewApp } from './pages/Apps'
import { BackupsPage } from './pages/Backups'
import { DockerPage } from './pages/Docker'
import { DomainsPage } from './pages/Domains'
import { UptimePage, UptimeSite } from './pages/Uptime'
import { Join, Login, Reset, Setup } from './pages/Gate'
import { MailPage } from './pages/Mail'
import { ActivityPage, Settings } from './pages/Misc'
import Overview, { productTone } from './pages/Overview'
import { Cluster, Platform, PlatformApp } from './pages/Platform'
import { NewProduct, ProductPage, Products } from './pages/Products'
import { NewServer, ServerPage, Servers } from './pages/Servers'
import './style.css'
import { Icon, Link, Loading, ShellProvider, useShell } from './ui'

const NAV = [['/', 'Overview', 'overview'], ['/products', 'Products', 'products'], ['/servers', 'Servers', 'servers'], ['/apps', 'Apps', 'apps'], ['/domains', 'Domains', 'globe'], ['/uptime', 'Uptime', 'pulse'], ['/backups', 'Backups', 'archive'], ['/mail', 'Mail', 'mail'], ['/platform', 'DigitalOcean', 'cloud'], ['/activity', 'Activity', 'activity'], ['/settings', 'Settings', 'settings']]

interface State { setup: boolean; user: User | null; version?: string }

function Root() {
  const [state, setState] = useState<State | null>(null)
  const [error, setError] = useState('')
  const load = useCallback(() => { get<State>('/state').then((s) => { setState(s); setError('') }, (e) => setError(e.message)) }, [])
  useEffect(() => {
    load()
    const out = () => setState((s) => s && { ...s, user: null })
    window.addEventListener('signed-out', out)
    return () => window.removeEventListener('signed-out', out)
  }, [load])
  if (!state) return <Loading error={error} retry={load} />
  if (state.setup) return <Setup onDone={load} />
  if (location.pathname === '/reset' && location.hash) return <Reset onDone={load} />
  if (!state.user && location.pathname === '/join') return <Join onDone={load} />
  if (!state.user) return <Login onDone={load} />
  return <ShellProvider user={state.user}><Frame version={state.version ?? ''} /></ShellProvider>
}

/** Keeps an error on one screen from taking the menu with it. */
class Screen extends Component<{ children: ReactNode }, { error: string }> {
  state = { error: '' }
  static getDerivedStateFromError(e: unknown) { return { error: e instanceof Error ? e.message : String(e) } }
  render() {
    if (!this.state.error) return this.props.children
    return <div className="col"><div className="note er">This screen ran into an error: {this.state.error}</div><div><button className="btn" onClick={() => location.reload()}>Load it again</button></div></div>
  }
}

function page(path: string, user: User) {
  const [, a, b, c, d, e] = path.split('/')
  switch (a) {
    case '': return <Overview />
    case 'products': return !b ? <Products /> : b === 'new' ? <NewProduct /> : <ProductPage key={b} id={+b} />
    case 'servers': return !b ? <Servers /> : b === 'new' ? <NewServer /> : c === 'docker' && d ? <DockerPage key={b + d} sid={b} project={d} tab={e ?? ''} /> : <ServerPage key={b} id={b} tab={c ?? ''} />
    case 'apps': return !b ? <Apps /> : b === 'new' ? <NewApp /> : <AppPage key={b} id={+b} tab={c ?? ''} />
    case 'domains': return <DomainsPage />
    case 'uptime': return b ? <UptimeSite key={b} id={+b} /> : <UptimePage />
    case 'backups': return <BackupsPage />
    case 'mail': return <MailPage />
    case 'platform': return b === 'cluster' && c ? <Cluster key={c} id={c} /> : b ? <PlatformApp key={b} id={b} /> : <Platform />
    case 'activity': return <ActivityPage />
    case 'settings': return user.limited ? <div className="empty">The settings are about everything in the panel, and you work with some servers and products. Ask the owner.</div> : <Settings />
  }
  return <div className="empty">There is nothing at this address.</div>
}

function Frame({ version }: { version: string }) {
  const { user, attempt } = useShell()
  const path = usePath()
  const [live, setLive] = useState(true)
  const [menu, setMenu] = useState(false)
  const [palette, setPalette] = useState(false)
  const [theme, setTheme] = useState(document.documentElement.dataset.theme ?? 'dark')
  const products = useData<Product[]>('/products', ['job', 'audit'])
  const servers = useData<Server[]>('/servers', ['server'])
  useEffect(() => connectLive(setLive), [])
  useEffect(() => setMenu(false), [path])
  useEffect(() => {
    const k = (e: KeyboardEvent) => { if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === 'k') { e.preventDefault(); setPalette((p) => !p) } }
    window.addEventListener('keydown', k)
    return () => window.removeEventListener('keydown', k)
  }, [])
  const first = '/' + path.split('/')[1]
  const title = NAV.find((n) => n[0] === first)?.[1] ?? 'Not found'
  useEffect(() => { document.title = `${title} · ItWorkedOnStaging` }, [title])
  const on = servers.data?.filter((s) => s.online).length ?? 0, all = servers.data?.filter((s) => s.enrolled).length ?? 0
  return (
    <div className="shell">
      <aside className={`side ${menu ? 'open' : ''}`}>
        <Link href="/" className="brand"><img src="/icon.svg" alt="" /><span>ItWorkedOnStaging<small>internal · {version}</small></span></Link>
        <nav aria-label="Main" className="col" style={{ gap: 2 }}>{NAV.filter(([href]) => !(user.limited && href === '/settings')).map(([href, label, icon]) => <Link key={href} href={href} className={`nav ${first === href ? 'on' : ''}`} aria-current={first === href ? 'page' : undefined}><Icon name={icon} />{label}</Link>)}</nav>
        {!!products.data?.length && <nav aria-label="Products" className="col" style={{ gap: 2 }}><div className="nav-title">Products</div>{products.data.map((p) => <Link key={p.id} href={`/products/${p.id}`} className={`nav ${path === `/products/${p.id}` ? 'on' : ''}`}><span className={`dot ${productTone(p)[0]}`} />{p.name}</Link>)}</nav>}
        <div className="card pn" style={{ marginTop: 'auto', padding: 10, gap: 6 }}><b className="sm wrap">{user.name}</b><span className="mu sm">{user.role}{user.limited && ', limited'} · 2FA on</span><button className="link sm" onClick={() => attempt(async () => { await post('/logout'); location.href = '/' })}>Sign out</button></div>
      </aside>
      <main style={{ minWidth: 0 }}>
        <div className="top">
          <button className="btn menu-btn" aria-label="Menu" aria-expanded={menu} onClick={() => setMenu(!menu)}><Icon name="menu" /></button>
          <b className="grow">{title}</b>
          <span className="chip"><span className={`dot ${!live ? 'er' : on < all ? 'wa' : 'ok'}`} />{live ? `${on} of ${all} online` : 'Reconnecting…'}</span>
          <button className="btn" aria-label="Search or jump" onClick={() => setPalette(true)}><Icon name="search" size={15} /><span className="mono mu keys">Ctrl K</span></button>
          <button className="btn" aria-label={`Switch to ${theme === 'dark' ? 'light' : 'dark'} mode`} onClick={() => { const t = theme === 'dark' ? 'light' : 'dark'; document.documentElement.dataset.theme = t; localStorage.setItem('theme', t); setTheme(t) }}><Icon name="moon" size={15} /></button>
        </div>
        <div className="page"><Screen key={path.split('/').slice(0, 3).join('/')}>{page(path, user)}</Screen></div>
      </main>
      {palette && <Palette onClose={() => setPalette(false)} />}
    </div>
  )
}

function Palette({ onClose }: { onClose: () => void }) {
  const { watch, attempt } = useShell()
  const [q, setQ] = useState('')
  const [sel, setSel] = useState(0)
  const [d, setD] = useState<{ servers: Server[]; products: Product[]; apps: AppT[]; do: DO } | null>(null)
  const box = useRef<HTMLDivElement>(null)
  useEffect(() => { Promise.all([get<Server[]>('/servers'), get<Product[]>('/products'), get<AppT[]>('/apps'), get<DO>('/do')]).then(([servers, products, apps, dos]) => setD({ servers, products, apps, do: dos }), () => {}) }, [])
  useLive((t) => { if (t === 'reconnected') setSel(0) })
  const items = useMemo(() => {
    const to = (href: string) => () => go(href)
    const l: { label: string; kind: string; run: () => void }[] = NAV.map(([h, n]) => ({ label: n, kind: 'Go to', run: to(h) }))
    d?.apps.filter((a) => !a.deleted).forEach((a) => {
      l.push({ label: a.name, kind: 'App', run: to(`/apps/${a.id}`) }, { label: `${a.name} logs`, kind: 'App', run: to(`/apps/${a.id}/logs`) }, { label: `${a.name} env vars`, kind: 'App', run: to(`/apps/${a.id}/env`) }, { label: `${a.name} files`, kind: 'App', run: to(`/apps/${a.id}/files`) }, { label: `${a.name} domains`, kind: 'App', run: to(`/apps/${a.id}/domains`) }, { label: `${a.name} backups`, kind: 'App', run: to(`/apps/${a.id}/backups`) })
      if ((a.spec.kind ?? 'node') === 'node' || a.spec.repo) l.push({ label: `Deploy ${a.name} (${a.environment})`, kind: 'Action', run: () => attempt(async () => watch((await post<{ id: number }>(`/apps/${a.id}/deploy`)).id)) })
    })
    d?.servers.forEach((s) => l.push({ label: s.name, kind: 'Server', run: to(`/servers/${s.id}`) }, { label: `${s.name} firewall and setup`, kind: 'Server', run: to(`/servers/${s.id}/setup`) }, { label: `${s.name} blocked addresses`, kind: 'Server', run: to(`/servers/${s.id}/protection`) }))
    d?.products.forEach((p) => l.push({ label: p.name, kind: 'Product', run: to(`/products/${p.id}`) }))
    d?.do.apps?.forEach((a) => l.push({ label: a.spec.name, kind: 'App Platform', run: to(`/platform/${a.id}`) }))
    l.push({ label: 'Attach a server', kind: 'Action', run: to('/servers/new') }, { label: 'New app', kind: 'Action', run: to('/apps/new') }, { label: 'New product', kind: 'Action', run: to('/products/new') })
    const words = q.toLowerCase().split(/\s+/).filter(Boolean)
    return l.filter((i) => words.every((w) => `${i.label} ${i.kind}`.toLowerCase().includes(w))).slice(0, 40)
  }, [d, q])
  useEffect(() => { box.current?.querySelector('.sel')?.scrollIntoView({ block: 'nearest' }) }, [sel])
  const pick = (i: number) => { const it = items[i]; if (it) { onClose(); it.run() } }
  return (
    <div className="veil" onMouseDown={(e) => { if (e.target === e.currentTarget) onClose() }}>
      <div className="pn modal" role="dialog" aria-modal="true" aria-label="Search or jump">
        <div className="pad" style={{ paddingBlock: 10, borderBottom: '1px solid var(--bd)' }}>
          <input className="inp" style={{ border: 0, background: 'none', fontSize: 15, outline: 'none' }} autoFocus aria-label="Search" role="combobox" aria-expanded="true" aria-controls="palette" aria-activedescendant={`pal-${sel}`} placeholder="Jump to an app, server or product, or run an action" value={q}
            onChange={(e) => { setQ(e.target.value); setSel(0) }}
            onKeyDown={(e) => {
              if (e.key === 'ArrowDown') { e.preventDefault(); setSel(Math.min(items.length - 1, sel + 1)) }
              else if (e.key === 'ArrowUp') { e.preventDefault(); setSel(Math.max(0, sel - 1)) }
              else if (e.key === 'Enter') { e.preventDefault(); pick(sel) } else if (e.key === 'Escape') onClose()
              else if (e.key === 'Tab') e.preventDefault()
            }} />
        </div>
        <div ref={box} id="palette" role="listbox" style={{ padding: 6, maxHeight: 380, overflow: 'auto' }}>
          {items.map((it, i) => <button key={it.kind + it.label} id={`pal-${i}`} role="option" aria-selected={i === sel} tabIndex={-1} className={`nav ${i === sel ? 'sel' : ''}`} style={{ justifyContent: 'space-between' }} onMouseMove={() => setSel(i)} onClick={() => pick(i)}><span className="wrap" style={{ color: 'var(--fg)' }}>{it.label}</span><span className="chip">{it.kind}</span></button>)}
          {!items.length && <div className="empty">Nothing matches.</div>}
        </div>
      </div>
    </div>
  )
}

createRoot(document.getElementById('root')!).render(<StrictMode><Root /></StrictMode>)
