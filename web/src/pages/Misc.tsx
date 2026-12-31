import { useState } from 'react'
import { ago, api, get, post, useData, type Audit, type DO, type Job, type Zones } from '../api'
import { Check, Code2FA, Err, Field, Loading, Panel, Tone, jobTone, useAction, useShell } from '../ui'
import { Activity } from './Overview'
import { TeamPanel } from './Team'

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
      {user.role === 'owner' && <TeamPanel />}
      <Panel title="DigitalOcean" side={<Tone level={data.connected ? (data.error ? 'wa' : 'ok') : ''}>{data.connected ? 'Connected' : 'Not connected'}</Tone>}>
        <form className="pad col" style={{ maxWidth: 620 }} onSubmit={(e) => { e.preventDefault(); save(f.token) }}>
          {data.error && <div className="note wa">{data.error}</div>}
          <span className="mu">Make a custom-scoped token in DigitalOcean with only what you use: <span className="mono">app:read, app:update, database:read, droplet:read</span> to see and deploy; add <span className="mono">database:create, database:update, database:view_credentials</span> to give apps a database on a cluster; add <span className="mono">droplet:create, droplet:update, droplet:delete, image:create, snapshot:read, ssh_key:read, regions:read, sizes:read, actions:read</span> to make, snapshot and destroy droplets. Never add the delete scopes of apps or databases; the panel has no use for them.</span>
          <Field label={data.connected ? 'Replace the token' : 'API token'} hint="Stored encrypted and never shown again."><input className="inp mono" type="password" autoComplete="off" required value={f.token} onChange={(e) => set({ ...f, token: e.target.value })} placeholder="dop_v1_…" /></Field>
          <Field label="2FA code"><input className="inp mono" inputMode="numeric" autoComplete="one-time-code" required placeholder="6 digits" value={f.code} onChange={(e) => set({ ...f, code: e.target.value })} /></Field>
          <Err text={act.error} />
          <div className="row"><button className="btn pri" disabled={act.busy || user.role !== 'owner'}>{act.busy ? 'Checking…' : 'Save token'}</button>{data.connected && <button type="button" className="btn" disabled={act.busy || f.code.length < 6} onClick={() => save('')}>Disconnect</button>}</div>
        </form>
      </Panel>
      <Cloudflare />
      <Alerts />
    </>
  )
}

function Cloudflare() {
  const { user, toast } = useShell()
  const { data, error, reload } = useData<Zones>('/cloudflare')
  const [f, set] = useState({ token: '', code: '' })
  const act = useAction()
  const save = (token: string) => act.run(async () => { await api('PUT', '/cloudflare/token', { token, code: f.code }); set({ token: '', code: '' }); toast(token ? 'Cloudflare connected.' : 'Cloudflare disconnected.'); reload() })
  return (
    <Panel title="Cloudflare" side={data && <Tone level={data.connected ? 'ok' : ''}>{data.connected ? `Connected, ${data.zones?.length ?? 0} ${data.zones?.length === 1 ? 'zone' : 'zones'}` : 'Not connected'}</Tone>}>
      <form className="pad col" style={{ maxWidth: 620 }} onSubmit={(e) => { e.preventDefault(); save(f.token) }}>
        {error && <Err text={error} />}
        <span className="mu">Used for DNS records and for certificates from Let's Encrypt. Make an API token with <span className="mono">Zone: Read</span> and <span className="mono">DNS: Edit</span>, for only the zones you want here. <span className="mono">Zone Settings: Read</span> is optional and lets the panel warn about a weak SSL mode.</span>
        <Field label={data?.connected ? 'Replace the token' : 'API token'} hint="Stored encrypted and never shown again."><input className="inp mono" type="password" autoComplete="off" required value={f.token} onChange={(e) => set({ ...f, token: e.target.value })} /></Field>
        <Code2FA value={f.code} set={(code) => set({ ...f, code })} />
        <Err text={act.error} />
        <div className="row"><button className="btn pri" disabled={act.busy || user.role !== 'owner'}>{act.busy ? 'Checking…' : 'Save token'}</button>{data?.connected && <button type="button" className="btn" disabled={act.busy || f.code.length < 6} onClick={() => save('')}>Disconnect</button>}</div>
      </form>
    </Panel>
  )
}

interface Notify { discord: string; host: string; port: number; user: string; pass: string; from: string; to: string }

function Alerts() {
  const { data, error, reload } = useData<{ settings: Notify; discord: boolean }>('/alerts')
  return <Panel title="Alerts">{data ? <AlertForm key={JSON.stringify(data)} now={data.settings} discord={data.discord} reload={reload} /> : <Loading error={error} retry={reload} />}</Panel>
}

function AlertForm({ now, discord, reload }: { now: Notify; discord: boolean; reload: () => void }) {
  const { user, toast, attempt } = useShell()
  const [f, set] = useState({ ...now, port: now.port || 587 })
  const [mail, setMail] = useState(!!now.host)
  const [keep, setKeep] = useState(discord)
  const [code, setCode] = useState('')
  const act = useAction()
  const text = (k: 'discord' | 'host' | 'user' | 'pass' | 'from' | 'to', more = {}) => <input className="inp mono" autoComplete="off" spellCheck={false} value={f[k]} onChange={(e) => set({ ...f, [k]: e.target.value })} {...more} />
  return (
    <form className="pad col" style={{ maxWidth: 620 }} onSubmit={(e) => { e.preventDefault(); act.run(async () => { await api('PUT', '/alerts', { ...(mail ? f : { discord: f.discord, host: '', port: 0, user: '', pass: '', from: '', to: '' }), keepDiscord: keep, code }); toast('Saved.'); reload() }) }}>
      <span className="mu">You hear about servers that go offline, sites that are down, full disks, failed deploys, backups and certificates, and again when they are fine. You also get a message each time an app is updated: on App Platform, and under PM2 or systemd on your servers.</span>
      {discord && <Check on={keep} set={setKeep}>Keep sending to the Discord channel that is set now</Check>}
      {!(discord && keep) && <Field label="Discord webhook" hint="Channel settings, Integrations, Webhooks. Leave empty for none.">{text('discord', { type: 'password', placeholder: 'https://discord.com/api/webhooks/…' })}</Field>}
      <Check on={mail} set={setMail}>Send email</Check>
      {mail && <><div className="fields"><Field label="SMTP server">{text('host', { required: true })}</Field><Field label="Port"><input className="inp" type="number" min={1} max={65535} value={f.port} onChange={(e) => set({ ...f, port: +e.target.value })} /></Field></div>
        <div className="fields"><Field label="User">{text('user')}</Field><Field label="Password" hint={now.host ? 'Leave empty to keep it.' : undefined}>{text('pass', { type: 'password' })}</Field></div>
        <div className="fields"><Field label="From">{text('from', { required: true, type: 'email' })}</Field><Field label="To">{text('to', { required: true, type: 'email' })}</Field></div></>}
      <Code2FA value={code} set={setCode} />
      <Err text={act.error} />
      <div className="row"><button className="btn pri" disabled={act.busy || user.role !== 'owner'}>Save</button>{(discord || !!now.host) && <button type="button" className="btn" onClick={() => attempt(() => post('/alerts/test'), 'Sent.')}>Send a test</button>}</div>
    </form>
  )
}
