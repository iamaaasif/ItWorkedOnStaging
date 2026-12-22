import { useState } from 'react'
import { ago, api, get, useData, type Audit, type DO, type Job } from '../api'
import { Err, Field, Loading, Panel, Tone, jobTone, useAction, useShell } from '../ui'
import { Activity } from './Overview'

export function ActivityPage() {
  const { watch, attempt } = useShell()
  const { data, error, reload } = useData<Audit[]>('/audit', ['audit'])
  const jobs = useData<Job[]>('/jobs', ['job'])
  const [older, setOlder] = useState<Audit[]>([])
  const [end, setEnd] = useState(false)
  if (!data) return <Loading error={error} retry={reload} />
  const seen = new Set(data.map((a) => a.id))
  const list = [...data, ...older.filter((a) => !seen.has(a.id))]
  return (
    <>
      <h1>Activity</h1>
      <Panel title="Jobs">{jobs.data?.length ? jobs.data.slice(0, 15).map((j) => (
        <div className="line" key={j.id}><Tone level={jobTone(j.status)}><button className="link" onClick={() => watch(j.id)}>{j.title}</button></Tone><span className="mu sm">{ago(j.started)} by {j.by}</span></div>
      )) : <div className="empty">No jobs yet.</div>}</Panel>
      <Panel title="Audit log" side={<span className="mu sm">Entries can't be changed or removed</span>}>
        <Activity list={list} />
        {!end && list.length >= 100 && <div className="pad"><button className="btn" onClick={() => attempt(async () => { const m = await get<Audit[]>(`/audit?before=${list.at(-1)!.id}`); setOlder([...older, ...m]); setEnd(m.length < 100) })}>Show older</button></div>}
      </Panel>
    </>
  )
}

export function Settings() {
  const { user, toast } = useShell()
  const { data, error, reload, setData } = useData<DO>('/do', ['do'])
  const [f, set] = useState({ token: '', code: '' })
  const act = useAction()
  const save = (token: string) => act.run(async () => { setData(await api<DO>('PUT', '/do/token', { token, code: f.code })); set({ token: '', code: '' }); toast(token ? 'DigitalOcean connected.' : 'DigitalOcean disconnected.') })
  if (!data) return <Loading error={error} retry={reload} />
  return (
    <>
      <h1>Settings</h1>
      <Panel title="DigitalOcean" side={<Tone level={data.connected ? (data.error ? 'wa' : 'ok') : ''}>{data.connected ? 'Connected' : 'Not connected'}</Tone>}>
        <form className="pad col" style={{ maxWidth: 620 }} onSubmit={(e) => { e.preventDefault(); save(f.token) }}>
          {data.error && <div className="note wa">{data.error}</div>}
          <span className="mu">Make a custom-scoped token in DigitalOcean with only <span className="mono">app:read</span>, <span className="mono">app:update</span>, <span className="mono">database:read</span> and <span className="mono">droplet:read</span>. Leave every delete scope off; the panel never needs one.</span>
          <Field label={data.connected ? 'Replace the token' : 'API token'} hint="Stored encrypted and never shown again."><input className="inp mono" type="password" autoComplete="off" required value={f.token} onChange={(e) => set({ ...f, token: e.target.value })} placeholder="dop_v1_…" /></Field>
          <Field label="2FA code"><input className="inp mono" inputMode="numeric" autoComplete="one-time-code" required placeholder="6 digits" value={f.code} onChange={(e) => set({ ...f, code: e.target.value })} /></Field>
          <Err text={act.error} />
          <div className="row"><button className="btn pri" disabled={act.busy || user.role !== 'owner'}>{act.busy ? 'Checking…' : 'Save token'}</button>{data.connected && <button type="button" className="btn" disabled={act.busy || f.code.length < 6} onClick={() => save('')}>Disconnect</button>}</div>
        </form>
      </Panel>
    </>
  )
}
