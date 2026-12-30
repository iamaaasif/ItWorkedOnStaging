import { ago, bytes, pct, useData, useLive, type Alert, type Audit, type DO, type Metrics, type Product, type Server } from '../api'
import { Icon, Link, Loading, Meter, Panel, Tone, useShell } from '../ui'

interface Data { servers: Server[]; products: Product[]; activity: Audit[]; alerts: Alert[]; do: DO }

export function serverTone(s: Server) { return !s.enrolled ? '' : s.online ? 'ok' : 'er' }

export function ServerTable({ servers }: { servers: Server[] }) {
  return (
    <div className="scroll">
      <table style={{ minWidth: 720 }}>
        <thead><tr><th>Server</th><th>Size</th><th>CPU</th><th>Memory</th><th>Disk</th><th>Apps</th></tr></thead>
        <tbody>
          {servers.map((s) => {
            const m = s.online ? s.metrics : null
            return (
              <tr key={s.id}>
                <td><Tone level={serverTone(s)}><span className="col tight" style={{ gap: 0 }}><Link href={`/servers/${s.id}`}><b>{s.name}</b></Link><span className="mono mu">{s.enrolled ? s.ip : 'Not attached yet'}</span>{s.tags.length > 0 && <span className="row" style={{ gap: 4, marginTop: 3 }}>{s.tags.map((t) => <span key={t} className="chip">{t}</span>)}</span>}</span></Tone></td>
                <td className="sm">{s.hello.cpus ? <>{s.droplet?.region.slug.toUpperCase() ?? s.hello.os}<div className="mono mu">{bytes(s.hello.memTotal)} · {s.hello.cpus} vCPU</div></> : ''}</td>
                {m ? <>
                  <td><Meter value={Math.round(m.cpu)} /></td><td><Meter value={pct(m.memUsed, m.memTotal)} /></td><td><Meter value={pct(m.diskUsed, m.diskTotal)} warn={85} bad={95} /></td>
                </> : <td colSpan={3} className="mu">{!s.enrolled ? 'Waiting for the install command to run' : s.online ? 'Waiting for the first reading' : `Offline, last seen ${ago(s.seen)}`}</td>}
                <td>{s.apps}</td>
              </tr>
            )
          })}
        </tbody>
      </table>
    </div>
  )
}

export function Activity({ list }: { list: Audit[] }) {
  return <>{list.map((a) => (
    <div className="line" key={a.id}>
      <span className="mono mu" style={{ width: 92, flex: 'none' }} title={new Date(a.at * 1000).toLocaleString()}>{ago(a.at)}</span>
      <span className="wrap"><b>{a.who}</b> <span className="mono">{a.action}</span> {a.target}{a.detail && <span className="mu"> · {a.detail}</span>}</span>
    </div>
  ))}</>
}

export function productTone(p: Product): ['ok' | 'wa' | 'er' | '', string] {
  if (!p.apps.length) return ['', 'No apps yet']
  const failed = p.apps.find((a) => a.last?.status === 'failed')
  if (failed) return ['er', 'Deploy failed']
  if (p.apps.some((a) => a.envPending)) return ['wa', 'Changes waiting']
  if (!p.apps.some((a) => a.live || !a.spec.repo && a.spec.kind && a.spec.kind !== 'node' && a.deployKey)) return ['', 'Not deployed']
  return ['ok', 'Healthy']
}

export function ProductCards({ products }: { products: Product[] }) {
  return (
    <div className="cards pad">
      {products.map((p) => {
        const [tone, word] = productTone(p)
        const last = p.apps.map((a) => a.last).filter((r) => r?.status === 'ok').sort((a, b) => b!.at - a!.at)[0]
        return (
          <Link key={p.id} href={`/products/${p.id}`} className="pn card">
            <span className="row between"><Tone level={tone}><b>{p.name}</b></Tone><span className={`sm ${tone ? 'c-' + tone : 'mu'}`}>{word}</span></span>
            <span className="row">{(['production', 'staging'] as const).filter((e) => p.apps.some((a) => a.environment === e)).map((e) => <span key={e} className="chip">{e}</span>)}</span>
            <span className="mu sm">{p.about || `${p.apps.length} ${p.apps.length === 1 ? 'app' : 'apps'}`}</span>
            {last && <span className="mono mu">Deployed {ago(last.at)} by {last.by}</span>}
          </Link>
        )
      })}
    </div>
  )
}

export default function Overview() {
  const { user } = useShell()
  const { data, error, reload, setData } = useData<Data>('/overview', ['server', 'job', 'audit', 'do'])
  useLive((t, d: { id: string; metrics: Metrics }) => {
    if (t === 'metrics') setData((p) => p && { ...p, servers: p.servers.map((s) => (s.id === d.id ? { ...s, metrics: d.metrics } : s)) })
  })
  if (!data) return <Loading error={error} retry={reload} />
  const apps = data.products.flatMap((p) => p.apps)
  const dos = data.do
  const online = data.servers.filter((s) => s.online).length
  const cost = dos.droplets?.reduce((n, d) => n + (d.size?.price_monthly ?? 0), 0) ?? 0
  const h = new Date().getHours()
  return (
    <>
      <div className="row between">
        <h1>{h < 12 ? 'Good morning' : h < 18 ? 'Good afternoon' : 'Good evening'}, {user.name.split(' ')[0]}</h1>
        <div className="row">{!user.limited && <Link className="btn" href="/servers/new"><Icon name="plus" size={14} />Server</Link>}<Link className="btn pri" href="/apps/new"><Icon name="plus" size={14} />App</Link></div>
      </div>
      {!data.servers.length && !user.limited && (
        <section className="pn empty"><b style={{ color: 'var(--fg)' }}>Attach your first server</b><span>Run one command on any Ubuntu 22.04 or 24.04 server and it shows up here.</span><Link className="btn pri" href="/servers/new">Attach a server</Link></section>
      )}
      <div className="cards" style={{ gridTemplateColumns: 'repeat(auto-fit, minmax(min(100%, 170px), 1fr))' }}>
        <div className="pn stat">Servers<b>{data.servers.length}</b><span className={online < data.servers.length ? 'c-wa' : 'c-ok'}>{online} online</span></div>
        <div className="pn stat">Apps<b>{apps.length + (dos.apps?.length ?? 0)}</b>{apps.length} on servers · {dos.apps?.length ?? 0} App Platform</div>
        <div className="pn stat">Needs attention<b>{data.alerts.length}</b><span className={data.alerts.length ? 'c-wa' : 'c-ok'}>{data.alerts.length ? 'See the list' : 'All good'}</span></div>
        <div className="pn stat">Droplets, monthly<b>{dos.connected ? `$${cost.toFixed(0)}` : '–'}</b>{dos.connected ? 'List price from DigitalOcean' : <Link href="/settings">Connect DigitalOcean</Link>}</div>
      </div>
      <div className="two">
        <Panel title="Products" side={<Link href="/products" className="sm">All products</Link>}>
          {data.products.length ? <ProductCards products={data.products} /> : <div className="empty"><span>A product groups its apps and their shared env vars, with production and staging.</span>{!user.limited && <Link className="btn" href="/products/new">Add a product</Link>}</div>}
        </Panel>
        <Panel title="Needs attention">
          {data.alerts.length ? data.alerts.map((a, i) => (
            <div className="line" key={i}>
              <span className={a.level === 'error' ? 'c-er' : 'c-wa'} style={{ alignSelf: 'flex-start', marginTop: 2 }}><Icon name="warn" /></span>
              <span className="col tight wrap" style={{ gap: 2 }}><Link href={a.link}><b>{a.title}</b></Link><span className="mu sm">{a.text}</span></span>
            </div>
          )) : <div className="line"><span className="c-ok"><Icon name="check" /></span>Nothing needs you right now</div>}
        </Panel>
      </div>
      {data.servers.length > 0 && <Panel title="Servers" side={!user.limited && <Link className="btn sm" href="/servers/new"><Icon name="plus" size={13} />Attach server</Link>}><ServerTable servers={data.servers} /></Panel>}
      <Panel title="Activity" side={<Link href="/activity" className="sm">Audit log</Link>}><Activity list={data.activity} /></Panel>
    </>
  )
}
