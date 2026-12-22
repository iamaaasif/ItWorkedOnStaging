import { useEffect, useState } from 'react'
import { ago, get, go, post, useData, type Deployment, type DO, type DOApp } from '../api'
import { Check, Code2FA, Err, Field, Icon, Link, Loading, Modal, Panel, Tone, useAction, useShell } from '../ui'

const word = (s: string) => { const w = s.toLowerCase().replaceAll('_', ' '); return w.charAt(0).toUpperCase() + w.slice(1) }
const phaseTone = (p: string) => (p === 'ACTIVE' ? 'ok' : p === 'ERROR' ? 'er' : p === 'SUPERSEDED' || p === 'CANCELED' ? '' : 'run') as 'ok' | 'er' | '' | 'run'

export function Platform() {
  const { data, error, reload } = useData<DO>('/do', ['do'])
  const [making, setMaking] = useState(false)
  if (!data) return <Loading error={error} retry={reload} />
  if (!data.connected) return <><h1>DigitalOcean</h1><section className="pn empty"><span>Connect DigitalOcean to see App Platform apps, managed databases and droplets here.</span><Link className="btn pri" href="/settings">Connect</Link></section></>
  return (
    <>
      <div className="row between"><h1>DigitalOcean</h1><span className="mu sm">Updated {ago(data.at)}</span></div>
      {data.error && <div className="note wa">{data.error} The last good lists are shown.</div>}
      <Panel title="App Platform" side={<span className="chip">No delete here</span>}>
        {data.apps?.length ? <div className="scroll"><table><thead><tr><th>App</th><th>State</th><th>Region</th><th>Last deploy</th></tr></thead><tbody>{data.apps.map((a) => (
          <tr key={a.id}><td><Link href={`/platform/${a.id}`}><b>{a.spec.name}</b></Link></td>
            <td>{a.in_progress_deployment ? <Tone level="run">{word(a.in_progress_deployment.phase)}</Tone> : a.active_deployment ? <Tone level={a.pinned_deployment ? 'wa' : 'ok'}>{a.pinned_deployment ? 'Rolled back' : 'Active'}</Tone> : <Tone level="">Never deployed</Tone>}</td>
            <td>{a.region?.slug?.toUpperCase()}</td><td className="mu sm">{a.active_deployment && ago(a.active_deployment.created_at)}</td></tr>
        ))}</tbody></table></div> : <div className="empty">No App Platform apps.</div>}
      </Panel>
      <div className="half">
        <Panel title="Managed databases" side={<span className="chip">No delete here</span>}>
          {data.databases?.length ? <div className="scroll"><table><thead><tr><th>Cluster</th><th>Engine</th><th>Region</th></tr></thead><tbody>{data.databases.map((d) => (
            <tr key={d.id}><td><Tone level={d.status === 'online' ? 'ok' : 'wa'}><b>{d.name}</b></Tone><div className="mono mu">{d.size} · {d.num_nodes} {d.num_nodes === 1 ? 'node' : 'nodes'}</div></td><td>{d.engine} {d.version}</td><td>{d.region.toUpperCase()}</td></tr>
          ))}</tbody></table></div> : <div className="empty">No managed databases.</div>}
        </Panel>
        <Panel title="Droplets" side={<button className="btn sm" onClick={() => setMaking(true)}><Icon name="plus" size={13} />Droplet</button>}>
          {data.droplets?.length ? <div className="scroll"><table><thead><tr><th>Droplet</th><th>Size</th><th>Monthly</th></tr></thead><tbody>{data.droplets.map((d) => (
            <tr key={d.id}><td><Tone level={d.status === 'active' ? 'ok' : 'wa'}><b>{d.name}</b></Tone><div className="mono mu">{d.networks.v4?.find((n) => n.type === 'public')?.ip_address} · {d.region.slug.toUpperCase()}</div></td><td>{d.memory / 1024} GB · {d.vcpus} vCPU</td><td>${d.size?.price_monthly}</td></tr>
          ))}</tbody></table></div> : <div className="empty">No droplets.</div>}
        </Panel>
      </div>
      {making && <NewDroplet onClose={() => setMaking(false)} />}
    </>
  )
}

interface Options {
  sizes: { slug: string; memory: number; vcpus: number; disk: number; price_monthly: number; regions: string[]; available: boolean; description: string }[] | null
  regions: { slug: string; name: string; available: boolean }[] | null; keys: { id: number; name: string }[] | null
}

function NewDroplet({ onClose }: { onClose: () => void }) {
  const { data, error } = useData<Options>('/do/options')
  const [f, set] = useState({ name: '', region: '', size: '', image: 'ubuntu-24-04-x64', backups: false, code: '' })
  const [keys, setKeys] = useState<number[] | null>(null)
  const act = useAction()
  const picked = keys ?? data?.keys?.map((k) => k.id) ?? []
  const sizes = data?.sizes?.filter((s) => s.available && s.regions.includes(f.region)) ?? []
  const size = sizes.find((s) => s.slug === f.size)
  return (
    <Modal title="New droplet" onClose={onClose}>
      {!data ? <Loading error={error} /> : <form className="col" onSubmit={(e) => { e.preventDefault(); act.run(async () => { const r = await post<{ id: string }>('/do/droplets', { ...f, keys: picked }); onClose(); go(`/servers/${r.id}`) }) }}>
        <span className="mu">It attaches itself to the panel when it's up, which takes a few minutes.</span>
        <div className="fields">
          <Field label="Name"><input className="inp mono" required autoFocus value={f.name} onChange={(e) => set({ ...f, name: e.target.value })} placeholder="web-2" /></Field>
          <Field label="Region"><select className="inp" required value={f.region} onChange={(e) => set({ ...f, region: e.target.value, size: '' })}><option value="">Pick one</option>{data.regions?.filter((r) => r.available).map((r) => <option key={r.slug} value={r.slug}>{r.name}</option>)}</select></Field>
        </div>
        <div className="fields">
          <Field label="Size"><select className="inp" required disabled={!f.region} value={f.size} onChange={(e) => set({ ...f, size: e.target.value })}><option value="">Pick one</option>{sizes.map((s) => <option key={s.slug} value={s.slug}>{s.memory / 1024} GB, {s.vcpus} vCPU, {s.disk} GB disk, ${s.price_monthly} ({s.description})</option>)}</select></Field>
          <Field label="System"><select className="inp" value={f.image} onChange={(e) => set({ ...f, image: e.target.value })}><option value="ubuntu-24-04-x64">Ubuntu 24.04</option><option value="ubuntu-22-04-x64">Ubuntu 22.04</option></select></Field>
        </div>
        <div className="col tight"><b className="sm">SSH keys that can log in</b>{data.keys?.length ? data.keys.map((k) => <Check key={k.id} on={picked.includes(k.id)} set={(on) => setKeys(on ? [...picked, k.id] : picked.filter((x) => x !== k.id))}>{k.name}</Check>) : <span className="mu sm">Add an SSH key in DigitalOcean first.</span>}</div>
        <Check on={f.backups} set={(backups) => set({ ...f, backups })}>DigitalOcean's own weekly droplet backups, at extra cost</Check>
        {size && <div className="note">This starts costing ${size.price_monthly} a month{f.backups && ', plus backups'}, charged by DigitalOcean.</div>}
        <Code2FA value={f.code} set={(code) => set({ ...f, code })} />
        <Err text={act.error} /><div><button className="btn pri" disabled={act.busy || !picked.length}>{size ? `Create for $${size.price_monthly} a month` : 'Create droplet'}</button></div>
      </form>}
    </Modal>
  )
}

export function PlatformApp({ id }: { id: string }) {
  const { attempt } = useShell()
  const { data, error, reload } = useData<{ app: DOApp; deployments: Deployment[] }>(`/do/apps/${id}`, ['do'])
  const [log, setLog] = useState<{ dep: string; type: 'BUILD' | 'DEPLOY' | 'RUN' } | null>(null)
  const [busy, setBusy] = useState(false)
  const moving = !!data?.app.in_progress_deployment
  useEffect(() => { if (!moving) return; const t = setInterval(reload, 5000); return () => clearInterval(t) }, [moving, reload])
  if (!data) return <Loading error={error} retry={reload} />
  const a = data.app, active = a.active_deployment
  const act = async (name: string, done: string, deployment = '') => { setBusy(true); await attempt(() => post(`/do/apps/${id}/${name}`, { deployment }), done); setBusy(false); reload() }
  return (
    <>
      <div className="row between">
        <div className="col tight"><Link href="/platform" className="sm">← DigitalOcean</Link><h1>{a.spec.name}</h1><div className="mono mu">App Platform · {a.region?.slug?.toUpperCase()}{/^https:\/\//.test(a.live_url) && <> · <a href={a.live_url} target="_blank" rel="noreferrer">{a.live_url.replace('https://', '')}</a></>}</div></div>
        <div className="row"><button className="btn" disabled={busy || moving} onClick={() => act('restart', 'Restarting.')}>Restart</button><button className="btn pri" disabled={busy || moving || !!a.pinned_deployment} onClick={() => act('deploy', 'Deploy started.')}>{moving ? 'Deploying…' : 'Deploy'}</button></div>
      </div>
      {a.pinned_deployment && !moving && <div className="note wa row between"><span>This app is pinned to a rollback, so new deploys are blocked. Keep it, or go back to the newest version.</span><div className="row"><button className="btn sm" disabled={busy} onClick={() => act('revert', 'Going back to the newest version.')}>Undo rollback</button><button className="btn sm pri" disabled={busy} onClick={() => act('commit', 'Rollback kept.')}>Keep it</button></div></div>}
      <Panel title="Deployments"><div className="scroll"><table style={{ minWidth: 640 }}><thead><tr><th>State</th><th>Cause</th><th>When</th><th /></tr></thead><tbody>{data.deployments.map((d) => (
        <tr key={d.id}><td><Tone level={phaseTone(d.phase)}>{word(d.phase)}</Tone></td><td className="wrap">{d.cause}</td><td className="mu sm">{ago(d.created_at)}</td>
          <td className="end"><span className="row" style={{ justifyContent: 'flex-end' }}>
            <button className="btn sm" onClick={() => setLog({ dep: d.id, type: d.id === active?.id ? 'RUN' : 'BUILD' })}>Logs</button>
            {d.id === a.in_progress_deployment?.id && <button className="btn sm" disabled={busy} onClick={() => act('cancel', 'Cancelled.', d.id)}>Cancel</button>}
            {d.phase === 'SUPERSEDED' && !a.pinned_deployment && !moving && <button className="btn sm" disabled={busy} onClick={() => act('rollback', 'Rolling back.', d.id)}>Roll back</button>}
          </span></td></tr>
      ))}</tbody></table></div></Panel>
      {log && <Logs app={id} log={log} set={setLog} />}
    </>
  )
}

function Logs({ app, log, set }: { app: string; log: { dep: string; type: 'BUILD' | 'DEPLOY' | 'RUN' }; set: (l: { dep: string; type: 'BUILD' | 'DEPLOY' | 'RUN' }) => void }) {
  const [text, setText] = useState<string | null>(null)
  const [error, setError] = useState('')
  const [n, setN] = useState(0)
  useEffect(() => {
    let stale = false
    setText(null); setError('')
    get<{ text: string }>(`/do/apps/${app}/logs?deployment=${log.dep}&type=${log.type}`).then((r) => { if (!stale) setText(r.text) }, (e) => { if (!stale) setError(e.message) })
    return () => { stale = true }
  }, [app, log.dep, log.type, n])
  return (
    <Panel title="Logs" side={<>{(['BUILD', 'DEPLOY', 'RUN'] as const).map((t) => <button key={t} className={`btn sm ${log.type === t ? 'pri' : ''}`} aria-pressed={log.type === t} onClick={() => set({ ...log, type: t })}>{word(t)}</button>)}<button className="btn sm" onClick={() => setN(n + 1)}>Refresh</button></>}>
      <div className="log" tabIndex={0} aria-label="Log">{error || (text === null ? 'Loading…' : text || 'Nothing logged.')}</div>
    </Panel>
  )
}
