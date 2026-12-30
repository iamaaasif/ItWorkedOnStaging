import { useState } from 'react'
import { api, go, post, useData, type DO, type Domain, type Env, type Product, type ProductLink } from '../api'
import { Err, Field, Icon, Link, Loading, Panel, Tone, useAction, useShell } from '../ui'
import { AppTable } from './Apps'
import { DockerApps } from './Docker'
import { EnvEditor } from './EnvEditor'
import { ProductCards } from './Overview'
import { AppHealth, sizes } from './Platform'

export function Products() {
  const { user } = useShell()
  const { data, error, reload } = useData<Product[]>('/products', ['job'])
  if (!data) return <Loading error={error} retry={reload} />
  return (
    <>
      <div className="row between"><h1>Products</h1>{!user.limited && <Link className="btn pri" href="/products/new"><Icon name="plus" size={14} />Product</Link>}</div>
      <section className="pn">{data.length ? <ProductCards products={data} /> : <div className="empty">A product groups its apps and their shared env vars, with production and staging.</div>}</section>
    </>
  )
}

function Form({ start, save, label }: { start: { name: string; about: string }; save: (f: { name: string; about: string }) => Promise<unknown>; label: string }) {
  const [f, set] = useState(start)
  const act = useAction()
  return (
    <form className="col" onSubmit={(e) => { e.preventDefault(); act.run(() => save(f)) }}>
      <Field label="Name"><input className="inp" value={f.name} onChange={(e) => set({ ...f, name: e.target.value })} placeholder="My shop" required maxLength={60} autoFocus /></Field>
      <Field label="What it is" hint="Optional, one line."><input className="inp" value={f.about} onChange={(e) => set({ ...f, about: e.target.value })} maxLength={300} /></Field>
      <Err text={act.error} />
      <div><button className="btn pri" disabled={act.busy}>{label}</button></div>
    </form>
  )
}

export function NewProduct() {
  return (
    <>
      <div className="col tight"><Link href="/products" className="sm">← Products</Link><h1>New product</h1></div>
      <section className="pn pad" style={{ maxWidth: 560 }}><Form start={{ name: '', about: '' }} label="Add product" save={async (f) => go(`/products/${(await post<{ id: number }>('/products', f)).id}`)} /></section>
    </>
  )
}

export function ProductPage({ id }: { id: number }) {
  const { destroy, toast } = useShell()
  const { data: p, error, reload } = useData<Product>(`/products/${id}`, ['job'])
  const [env, setEnv] = useState<Env>('production')
  const [edit, setEdit] = useState(false)
  if (!p) return <Loading error={error} retry={reload} />
  const apps = p.apps.filter((a) => a.environment === env)
  return (
    <>
      <div className="row between">
        <div className="col tight"><Link href="/products" className="sm">← Products</Link><h1>{p.name}</h1>{p.about && <span className="mu">{p.about}</span>}</div>
        <div className="row"><button className="btn" onClick={() => setEdit(!edit)}>Edit</button><Link className="btn pri" href={`/apps/new?product=${id}&env=${env}`}><Icon name="plus" size={14} />App</Link></div>
      </div>
      {edit && <section className="pn pad" style={{ maxWidth: 560 }}><Form start={{ name: p.name, about: p.about }} label="Save" save={async (f) => { await api('PUT', `/products/${id}`, f); setEdit(false); toast('Saved.'); reload() }} /></section>}
      <div className="row" role="group" aria-label="Environment">
        {(['production', 'staging'] as const).map((e) => <button key={e} className={`btn ${env === e ? 'pri' : ''}`} aria-pressed={env === e} onClick={() => setEnv(e)}>{e === 'production' ? 'Production' : 'Staging'}</button>)}
      </div>
      <Panel title={`Apps in ${env}`}>{apps.length ? <AppTable apps={apps} hideProduct /> : <div className="empty">No apps in {env} yet.</div>}</Panel>
      <DockerApps product={id} env={env} />
      <Linked id={id} env={env} apps={apps.map((a) => a.id)} />
      <EnvEditor key={env} title="Shared env vars" hint={`Every ${env} app of ${p.name} on your servers gets these. An app can override one by setting the same name.`} scope={{ product: id, app: 0, env }} />
      <Panel title="Danger zone"><div className="pad row between"><span className="mu">A product can be deleted once it has no apps.</span><button className="btn dan" onClick={() => destroy('product.delete', String(id), () => go('/products'))}>Delete product…</button></div></Panel>
    </>
  )
}

/** App Platform apps, clusters and domains that belong to a product. */
function Linked({ id, env, apps }: { id: number; env: Env; apps: number[] }) {
  const { attempt } = useShell()
  const { data: dos } = useData<DO>('/do', ['do'])
  const { data: links, reload } = useData<ProductLink[]>('/links')
  const { data: domains } = useData<{ domains: Domain[] }>('/domains', ['domain'])
  const [pick, setPick] = useState('')
  const mine = links?.filter((l) => l.productId === id && l.environment === env) ?? []
  const has = (kind: string, ref: string) => mine.some((l) => l.kind === kind && l.ref === ref)
  const save = (kind: string, ref: string, on: boolean) => attempt(() => post(`/products/${id}/links`, { environment: env, kind, ref, on }), on ? 'Added.' : 'Taken off this product. Nothing in DigitalOcean changed.').then(() => { setPick(''); reload() })
  const free = [...(dos?.apps ?? []).filter((a) => !has('platform', a.id)).map((a) => [`platform:${a.id}`, a.spec.name, 'App Platform']), ...(dos?.databases ?? []).filter((d) => !has('cluster', d.id)).map((d) => [`cluster:${d.id}`, d.name, 'Database cluster'])]
  const hosts = domains?.domains.filter((d) => apps.includes(d.appId)) ?? []
  return (
    <>
      {(dos?.connected || mine.length > 0) && <Panel title="In DigitalOcean" side={free.length > 0 && <><select className="inp" style={{ width: 220 }} aria-label="App or cluster to add" value={pick} onChange={(e) => setPick(e.target.value)}><option value="">Add an app or cluster</option>{['App Platform', 'Database cluster'].map((g) => <optgroup key={g} label={g}>{free.filter((x) => x[2] === g).map(([v, n]) => <option key={v} value={v}>{n}</option>)}</optgroup>)}</select><button className="btn sm" disabled={!pick} onClick={() => { const [k, r] = pick.split(':'); save(k, r, true) }}>Add</button></>}>
        {!mine.length ? <div className="empty">Nothing from App Platform or your clusters belongs to {env} yet.</div> : mine.map((l) => {
          const a = l.kind === 'platform' ? dos?.apps?.find((x) => x.id === l.ref) : undefined, d = l.kind === 'cluster' ? dos?.databases?.find((x) => x.id === l.ref) : undefined
          return (
            <div className="line" key={l.kind + l.ref} style={{ alignItems: 'center' }}>
              <span className="grow wrap"><Link href={`/platform/${l.kind === 'cluster' ? 'cluster/' : ''}${l.ref}`}><b>{l.name}</b></Link><div className="mu sm">{a ? `App Platform · ${sizes(a)}` : d ? `${d.engine} ${d.version} · ${d.size}` : 'No longer in DigitalOcean'}</div></span>
              {a && <AppHealth app={a} />}{d && <Tone level={d.status === 'online' ? 'ok' : 'wa'}>{d.status}</Tone>}
              <button className="btn sm" onClick={() => save(l.kind, l.ref, false)}>Take off</button>
            </div>
          )
        })}
      </Panel>}
      {hosts.length > 0 && <Panel title="Domains">{hosts.map((d) => <div className="line" key={d.id}><Tone level={d.status === 'active' ? 'ok' : d.status === 'failed' ? 'er' : 'wa'}><b>{d.host}</b></Tone><span className="mu grow">{d.app}</span></div>)}</Panel>}
    </>
  )
}
