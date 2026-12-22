import { useState } from 'react'
import { api, go, post, useData, type Env, type Product } from '../api'
import { Err, Field, Icon, Link, Loading, Panel, useAction, useShell } from '../ui'
import { AppTable } from './Apps'
import { EnvEditor } from './EnvEditor'
import { ProductCards } from './Overview'

export function Products() {
  const { data, error, reload } = useData<Product[]>('/products', ['job'])
  if (!data) return <Loading error={error} retry={reload} />
  return (
    <>
      <div className="row between"><h1>Products</h1><Link className="btn pri" href="/products/new"><Icon name="plus" size={14} />Product</Link></div>
      <section className="pn">{data.length ? <ProductCards products={data} /> : <div className="empty">A product groups its apps and their shared env vars, with production and staging.</div>}</section>
    </>
  )
}

function Form({ start, save, label }: { start: { name: string; about: string }; save: (f: { name: string; about: string }) => Promise<unknown>; label: string }) {
  const [f, set] = useState(start)
  const act = useAction()
  return (
    <form className="col" onSubmit={(e) => { e.preventDefault(); act.run(() => save(f)) }}>
      <Field label="Name"><input className="inp" value={f.name} onChange={(e) => set({ ...f, name: e.target.value })} placeholder="Dakly" required maxLength={60} autoFocus /></Field>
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
        <div className="row"><button className="btn" onClick={() => setEdit(!edit)}>Edit</button><Link className="btn pri" href={`/apps/new?product=${id}&env=${env}`}><Icon name="plus" size={14} />Node app</Link></div>
      </div>
      {edit && <section className="pn pad" style={{ maxWidth: 560 }}><Form start={{ name: p.name, about: p.about }} label="Save" save={async (f) => { await api('PUT', `/products/${id}`, f); setEdit(false); toast('Saved.'); reload() }} /></section>}
      <div className="row" role="group" aria-label="Environment">
        {(['production', 'staging'] as const).map((e) => <button key={e} className={`btn ${env === e ? 'pri' : ''}`} aria-pressed={env === e} onClick={() => setEnv(e)}>{e === 'production' ? 'Production' : 'Staging'}</button>)}
      </div>
      <Panel title={`Apps in ${env}`}>{apps.length ? <AppTable apps={apps} hideProduct /> : <div className="empty">No apps in {env} yet.</div>}</Panel>
      <EnvEditor key={env} title="Shared env vars" hint={`Every ${env} app of ${p.name} gets these. An app can override one by setting the same name.`} scope={{ product: id, app: 0, env }} />
      <Panel title="Danger zone"><div className="pad row between"><span className="mu">A product can be deleted once it has no apps.</span><button className="btn dan" onClick={() => destroy('product.delete', String(id), () => go('/products'))}>Delete product…</button></div></Panel>
    </>
  )
}
