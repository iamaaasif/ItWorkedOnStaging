import { useEffect, useState } from 'react'
import { ago, get, post, useData, type Deployment, type DO, type DOApp } from '../api'
import { Link, Loading, Panel, Tone, useShell } from '../ui'

const word = (s: string) => { const w = s.toLowerCase().replaceAll('_', ' '); return w.charAt(0).toUpperCase() + w.slice(1) }
const phaseTone = (p: string) => (p === 'ACTIVE' ? 'ok' : p === 'ERROR' ? 'er' : p === 'SUPERSEDED' || p === 'CANCELED' ? '' : 'run') as 'ok' | 'er' | '' | 'run'

export function Platform() {
  const { data, error, reload } = useData<DO>('/do', ['do'])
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
        <Panel title="Droplets">
          {data.droplets?.length ? <div className="scroll"><table><thead><tr><th>Droplet</th><th>Size</th><th>Monthly</th></tr></thead><tbody>{data.droplets.map((d) => (
            <tr key={d.id}><td><Tone level={d.status === 'active' ? 'ok' : 'wa'}><b>{d.name}</b></Tone><div className="mono mu">{d.networks.v4?.find((n) => n.type === 'public')?.ip_address} · {d.region.slug.toUpperCase()}</div></td><td>{d.memory / 1024} GB · {d.vcpus} vCPU</td><td>${d.size?.price_monthly}</td></tr>
          ))}</tbody></table></div> : <div className="empty">No droplets.</div>}
        </Panel>
      </div>
    </>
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
