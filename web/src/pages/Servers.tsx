import { useEffect, useState } from 'react'
import { ago, api, bytes, get, pct, post, span, useData, useLive, type App, type Metrics, type Server, type Service } from '../api'
import { Copy, Err, Field, Icon, Link, Loading, Panel, Tags, Tone, useAction, useAdmin, useFilter, useShell } from '../ui'
import { UsageHistory } from './Chart'
import { AppTable } from './Apps'
import { ServerTable, serverTone } from './Overview'
import { ServerDatabases } from './Browse'
import { DockerTab } from './Docker'
import { RunningTab } from './Running'
import { ServerFiles } from './ServerFiles'
import { CyberTab } from './CyberPanel'
import { GuardTab, SetupTab, SnapshotTab, SurveyTab } from './ServerTabs'

export function Servers() {
  const { user } = useShell()
  const { data, error, reload, setData } = useData<Server[]>('/servers', ['server'])
  useLive((t, d) => { if (t === 'metrics') setData((p) => p && p.map((s) => (s.id === d.id ? { ...s, metrics: d.metrics } : s))) })
  const f = useFilter(data ?? [], (s) => `${s.ip} ${s.hello.hostname} ${s.hello.os}`)
  if (!data) return <Loading error={error} retry={reload} />
  return (
    <>
      <div className="row between"><h1>Servers</h1>{!user.limited && <Link className="btn pri" href="/servers/new"><Icon name="plus" size={14} />Attach server</Link>}</div>
      {f.bar}
      <section className="pn">{data.length ? f.shown.length ? <ServerTable servers={f.shown} /> : <div className="empty">Nothing matches.</div> : <div className="empty">No servers yet. Attach one with a single command.</div>}</section>
    </>
  )
}

export function NewServer() {
  const [name, setName] = useState('')
  const [made, setMade] = useState<{ id: string; command: string } | null>(null)
  const act = useAction()
  return (
    <>
      <div className="col tight"><Link href="/servers" className="sm">← Servers</Link><h1>Attach a server</h1></div>
      {!made ? (
        <section className="pn pad" style={{ maxWidth: 560 }}>
          <form className="col" onSubmit={(e) => { e.preventDefault(); act.run(async () => setMade(await post('/servers', { name }))) }}>
            <Field label="Name" hint="Ubuntu 22.04 or 24.04 with root. A server that already runs something is only watched until you allow changes; other Linux systems can only be watched."><input className="inp" value={name} onChange={(e) => setName(e.target.value)} placeholder="web-1" autoFocus required maxLength={60} /></Field>
            <Err text={act.error} />
            <div><button className="btn pri" disabled={act.busy}>Get the install command</button></div>
          </form>
        </section>
      ) : <Install id={made.id} command={made.command} />}
    </>
  )
}

function Install({ id, command }: { id: string; command: string }) {
  const { data } = useData<{ server: Server }>(`/servers/${id}`, ['server'])
  return (
    <section className="pn pad col" style={{ maxWidth: 860 }}>
      <p>Run this on the server. It works once, for the next 30 minutes.</p>
      <Copy text={command} />
      <p className="mu sm">It installs a small agent that dials out to this panel, so no port has to be opened on the server. If anything already runs there, the agent starts watch-only and changes nothing.</p>
      {data?.server.online ? <div className="row"><Tone level="ok"><b>{data.server.hello.hostname} is connected</b></Tone><Link className="btn pri" href={`/servers/${id}`}>Open server</Link></div> : <Tone level="run">Waiting for the server…</Tone>}
    </section>
  )
}

function Spark({ list, max }: { list: number[]; max: number }) {
  if (list.length < 2) return <span className="mu sm" style={{ height: 44 }}>The graph fills in over the next minutes</span>
  const pts = list.map((v, i) => `${(i / (list.length - 1)) * 300},${42 - 40 * Math.min(1, v / (max || 1))}`).join(' ')
  return (
    <svg className="spark" viewBox="0 0 300 44" preserveAspectRatio="none" aria-hidden="true">
      <polygon points={`0,44 ${pts} 300,44`} fill="var(--acb)" /><polyline points={pts} fill="none" stroke="var(--ac)" strokeWidth="1.5" vectorEffect="non-scaling-stroke" />
    </svg>
  )
}

export function ServerPage({ id, tab }: { id: string; tab: string }) {
  const admin = useAdmin()
  const { attempt, destroy } = useShell()
  const { data, error, reload, setData } = useData<{ server: Server; apps: App[]; history: Metrics[] }>(`/servers/${id}`, ['server', 'job'])
  const [command, setCommand] = useState('')
  useLive((t, d) => {
    if (t !== 'metrics' || d.id !== id) return
    setData((p) => {
      if (!p) return p
      const last = p.history.at(-1)
      const fresh = !last || Date.parse(d.metrics.at) - Date.parse(last.at) >= 60000
      return { ...p, server: { ...p.server, metrics: d.metrics }, history: fresh ? [...p.history, d.metrics].slice(-360) : p.history }
    })
  })
  if (!data) return <Loading error={error} retry={reload} />
  const s = data.server, m = s.online ? s.metrics : null, h = data.history
  const watching = s.hello.mode === 'watch'
  const tabs = [['', 'Overview'], ...(s.online ? [['setup', 'Setup'], ['protection', 'Protection'], ['running', 'Node.js and services'], ['existing', 'Already here'], ['docker', 'Docker'], ...(admin ? [['databases', 'Databases'], ['files', 'Files']] : []), ...(s.hello.cyberPanel ? [['cyberpanel', 'CyberPanel']] : [])] : []), ...(s.droplet ? [['snapshots', 'Snapshots and backups']] : [])]
  const stat = (label: string, value: string, list: number[], max: number) => (
    <div className="pn stat">{label}<b style={{ fontSize: 20 }}>{value}</b><Spark list={list} max={max} /></div>
  )
  return (
    <>
      <div className="row between">
        <div className="col tight">
          <Link href="/servers" className="sm">← Servers</Link>
          <div className="row"><h1>{s.name}</h1><span className="chip"><span className={`dot ${serverTone(s)}`} />{!s.enrolled ? 'Not attached' : s.online ? 'Online' : 'Offline'}</span>{watching && <span className="chip wa">Watch-only</span>}{s.protected && <span className="chip"><Icon name="shield" size={12} />Protected</span>}<Tags kind="server" id={s.id} tags={s.tags} onSaved={reload} /></div>
          {s.enrolled && <div className="mono mu wrap">{s.ip} · {s.hello.os} · {bytes(s.hello.memTotal)} · {s.hello.cpus} vCPU · agent {s.hello.version}{m && ` · up ${span(m.uptime)}`}</div>}
        </div>
        {!watching && !s.destroyed && <div className="row"><Link className="btn pri" href={`/apps/new?server=${s.id}`}><Icon name="plus" size={14} />App</Link></div>}
      </div>
      {s.destroyed > 0 && <div className="note wa">This droplet was destroyed {ago(s.destroyed)}. Its apps can be brought back on another server from <Link href="/backups">Backups</Link>.</div>}
      {watching && <div className="note row between"><span className="grow">{s.hello.supported === false ? `The panel only watches this server: it can manage Ubuntu 22.04 and 24.04, and this is ${s.hello.os}.` : 'The panel only looks at this server and changes nothing on it. Its agent refuses anything else until you allow it.'}{s.hello.cyberPanel && ' What you do on the CyberPanel tab goes through CyberPanel, once you connect it there.'}</span>{s.hello.supported !== false && <button className="btn sm" onClick={() => destroy('server.manage', id, reload)}>Allow changes…</button>}</div>}
      {!s.destroyed && !s.online && s.enrolled && <div className="note wa">The panel can't reach this server; it was last seen {ago(s.seen)}. Its apps keep running. The agent reconnects by itself. If it doesn't, check it there with <span className="mono">systemctl status iwos-agent</span>.</div>}
      {!s.online && !s.destroyed && (command ? <Install id={s.id} command={command} /> : <div><button className="btn" onClick={() => attempt(async () => setCommand((await post<{ command: string }>(`/servers/${id}/token`)).command))}>Get a new install command</button></div>)}
      {tabs.length > 1 && <nav className="tabs" aria-label="Server sections">{tabs.map(([k, l]) => <Link key={k} href={`/servers/${id}${k && '/' + k}`} className={tab === k ? 'on' : ''} aria-current={tab === k ? 'page' : undefined}>{l}</Link>)}</nav>}
      {s.online && tab === 'setup' && <SetupTab s={s} watching={watching} />}
      {s.online && tab === 'protection' && <GuardTab s={s} watching={watching} />}
      {s.online && tab === 'running' && <RunningTab s={s} watching={watching} />}
      {s.online && tab === 'existing' && <SurveyTab s={s} />}
      {s.online && admin && tab === 'databases' && <ServerDatabases base={`/servers/${s.id}`} server={s.name} watching={watching} />}
      {s.online && admin && tab === 'files' && <ServerFiles base={`/servers/${s.id}`} name={s.name} />}
      {s.online && tab === 'docker' && <DockerTab s={s} watching={watching} />}
      {s.online && tab === 'cyberpanel' && <CyberTab s={s} watching={watching} />}
      {s.droplet && tab === 'snapshots' && <SnapshotTab s={s} />}
      {(tab === '' || !tabs.some(([k]) => k === tab)) && <>
      {m && (
        <div className="cards">
          {stat('CPU', `${Math.round(m.cpu)}%`, h.map((x) => x.cpu), 100)}
          {stat('Memory', `${bytes(m.memUsed)} of ${bytes(m.memTotal)}`, h.map((x) => pct(x.memUsed, x.memTotal)), 100)}
          {stat('Disk', `${bytes(m.diskUsed)} of ${bytes(m.diskTotal)}`, h.map((x) => pct(x.diskUsed, x.diskTotal)), 100)}
          {stat('Network out', `${bytes(m.netOut)}/s`, h.map((x) => x.netOut), Math.max(1, ...h.map((x) => x.netOut)))}
        </div>
      )}
      <Panel title="Apps on this server" side={<span className="mu sm">Each one runs as its own system user</span>}>
        {data.apps.some((a) => !a.deleted) ? <AppTable apps={data.apps.filter((a) => !a.deleted)} /> : <div className="empty">No apps here yet.</div>}
      </Panel>
      <UsageHistory id={id} />
      {s.online && <Services id={id} watching={watching} />}
      <Panel title="Danger zone">
        <div className="pad row between">
          <span className="grow mu" style={{ minWidth: 220 }}>{s.protected ? `${s.name} is protected, so it can't be detached until the protection is removed.` : 'Detaching removes the server from the panel. The droplet and everything on it keep running.'}</span>
          {s.protected
            ? <button className="btn" onClick={() => destroy('server.unprotect', id, reload)}>Remove protection…</button>
            : <><button className="btn" onClick={() => attempt(() => api('POST', `/servers/${id}/protect`, {}), 'Protected.').then(reload)}>Protect</button><button className="btn dan" onClick={() => destroy('server.remove', id, () => { location.href = '/servers' })}>Detach server…</button></>}
        </div>
        {!watching && s.online && !data.apps.length && <div className="pad row between" style={{ borderTop: '1px solid var(--bd)' }}><span className="grow mu">Watch-only makes the agent refuse every change.</span><button className="btn" onClick={() => attempt(() => post(`/servers/${id}/watch`), 'The panel only watches now.').then(reload)}>Make watch-only</button></div>}
        {s.droplet && !s.protected && <div className="pad row between" style={{ borderTop: '1px solid var(--bd)' }}><span className="grow mu">Destroying the droplet deletes it in DigitalOcean, after backing up every app and taking a snapshot.</span><button className="btn dan" onClick={() => destroy('droplet.destroy', id, reload)}>Destroy droplet…</button></div>}
      </Panel>
      </>}
    </>
  )
}

function Services({ id, watching }: { id: string; watching: boolean }) {
  const { attempt } = useShell()
  const [list, setList] = useState<Service[] | null>(null)
  const [error, setError] = useState('')
  const [busy, setBusy] = useState('')
  const load = () => get<Service[] | null>(`/servers/${id}/services`).then((l) => { setList(l ?? []); setError('') }, (e) => setError(e.message))
  useEffect(() => { load(); const t = setInterval(load, 20000); return () => clearInterval(t) }, [id])
  const act = async (name: string, action: string) => {
    setBusy(name)
    await attempt(() => post(`/servers/${id}/services`, { name, action }), `${name.replace('.service', '')}: ${action} done.`)
    setBusy(''); load()
  }
  return (
    <Panel title="Services">
      {!list ? <Loading error={error} retry={load} /> : !list.length ? <div className="empty">None of the services the panel manages are installed here.</div> : (
        <div className="scroll"><table><thead><tr><th>Service</th><th>State</th><th>Memory</th><th /></tr></thead><tbody>
          {list.map((s) => (
            <tr key={s.name}>
              <td><b>{s.name.replace('.service', '')}</b><div className="mu sm">{s.desc}</div></td>
              <td><Tone level={s.active === 'active' ? 'ok' : s.active === 'failed' ? 'er' : s.active === 'activating' ? 'wa' : ''}>{s.active} ({s.sub})</Tone></td>
              <td className="mono">{s.memory ? bytes(s.memory) : ''}</td>
              <td className="end">{!watching && !s.name.startsWith('iwos-') && <button className="btn sm" disabled={!!busy} onClick={() => act(s.name, s.name.startsWith('nginx') ? 'reload' : 'restart')}>{busy === s.name ? 'Working…' : s.name.startsWith('nginx') ? 'Reload' : 'Restart'}</button>}</td>
            </tr>
          ))}
        </tbody></table></div>
      )}
    </Panel>
  )
}
