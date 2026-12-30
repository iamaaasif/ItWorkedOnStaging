import { useState } from 'react'
import { ago, api, bytes, go, post, useData, when, type App, type Backups, type DockerApp, type Every, type Job, type Keep, type MailServer, type OwnDB, type Plan, type Point, type Product, type Server, type Store } from '../api'
import { Check, Code2FA, Copy, Err, Field, Icon, Link, Loading, Modal, Panel, Tone, useAction, useShell } from '../ui'
import { ServerSelect } from './Domains'

const DAYS = ['Sunday', 'Monday', 'Tuesday', 'Wednesday', 'Thursday', 'Friday', 'Saturday']

/** The hours are kept in UTC, so summer time moves them by an hour; people see their own time. */
function localTime(atHour: number, every: Every) {
  const d = new Date(Date.UTC(2026, 10, 1 + (every === 'weekly' ? Math.floor(atHour / 24) : 0), atHour % 24)) // 1 November 2026 is a Sunday
  return { day: d.getDay(), time: d.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' }), mins: d.getHours() * 60 + d.getMinutes() }
}
function planWord(p: Plan) {
  const t = localTime(p.atHour, p.every)
  return { hourly: 'Every hour', '6h': 'Every 6 hours', daily: `Daily at ${t.time}`, weekly: `${DAYS[t.day]}s at ${t.time}` }[p.every]
}
const why: Record<string, string> = { schedule: 'on schedule' }

/** What a backup page is about, when not all of it. */
interface One { kind: 'app' | 'docker' | 'db'; id: number }

/** All backups, or those of one app or database. */
export function BackupsPage({ app: own, docker, db }: { app?: App; docker?: DockerApp; db?: OwnDB }) {
  const app: One | undefined = own ? { kind: 'app', id: own.id } : docker ? { kind: 'docker', id: docker.id } : db && { kind: 'db', id: db.id }
  const thing = db ? 'database' : 'app'
  const { attempt, watch, destroy, user } = useShell()
  const { data, error, reload } = useData<Backups>(`/backups${app ? `?${app.kind}=${app.id}` : ''}`, ['backup', 'job'])
  const servers = useData<Server[]>('/servers', ['server'])
  const [plan, setPlan] = useState<Plan | 'new' | null>(null)
  const [adding, setAdding] = useState(false)
  const [key, setKey] = useState<Store | null>(null)
  const [point, setPoint] = useState<Point | null>(null)
  const [find, setFind] = useState('')
  if (!data) return <Loading error={error} retry={reload} />
  const { stores } = data
  const plans = data.plans.filter((p) => !app || p.appId === app.id && p.kind === app.kind)
  const points = data.points.filter((p) => p.name.toLowerCase().includes(find.toLowerCase()))
  const unsaved = stores.filter((s) => !s.keySaved)
  const run = (body: object) => attempt(async () => watch((await post<Job>('/backups/run', body)).id))
  return (
    <>
      {!app && <div className="row between"><h1>Backups</h1>{stores.length > 0 && <button className="btn pri" onClick={() => setPlan('new')}><Icon name="plus" size={14} />Schedule</button>}</div>}
      {unsaved.map((s) => <div key={s.id} className="note wa row between"><span className="grow">Save the recovery key of {s.name} somewhere outside this panel. If the panel is ever lost, the backups can't be opened without it.</span><button className="btn sm" onClick={() => setKey(s)}>Show the key</button></div>)}
      {!stores.length ? <section className="pn empty"><b style={{ color: 'var(--fg)' }}>Add a place for backups</b><span>Cloudflare R2, DigitalOcean Spaces, Amazon S3 or another S3 bucket. Backups are encrypted before they leave the server.</span>{user.role === 'owner' && <button className="btn pri" onClick={() => setAdding(true)}>Add a destination</button>}</section> : <>
        <Panel title="Schedules" side={app && <><button className="btn sm" onClick={() => run({ kind: app.kind, appId: app.id, storeId: plans[0]?.storeId ?? stores[0].id })}>Back up now</button><button className="btn sm" onClick={() => setPlan('new')}><Icon name="plus" size={13} />Schedule</button></>}>
          {!plans.length ? <div className="empty">{app ? `This ${thing} isn't backed up on a schedule.` : 'Nothing is backed up on a schedule.'}</div> : <div className="scroll"><table style={{ minWidth: 700 }}><thead><tr><th>What</th><th>When</th><th>Last</th><th>Next</th><th /></tr></thead><tbody>{plans.map((p) => (
            <tr key={p.id}><td><b>{p.kind === 'mail' ? `Mail on ${p.name}` : p.kind === 'server' ? `Settings of ${p.name}` : p.name}</b><div className="mu sm">to {p.store}</div></td><td>{planWord(p)}</td>
              <td>{p.error ? <Tone level="er"><span className="wrap sm">{p.error}</span></Tone> : p.lastOk ? <Tone level="ok">{ago(p.lastOk)}</Tone> : <span className="mu">Not yet</span>}</td>
              <td className="sm">{p.paused ? <span className="chip wa">Paused</span> : when(p.next)}</td>
              <td className="end"><span className="row" style={{ justifyContent: 'flex-end', flexWrap: 'nowrap' }}><button className="btn sm" onClick={() => run({ id: p.id })}>Run now</button><button className="btn sm" onClick={() => setPlan(p)}>Edit</button><button className="btn sm dan" onClick={() => destroy('plan.delete', String(p.id), reload)}>Delete…</button></span></td></tr>
          ))}</tbody></table></div>}
        </Panel>
        <Panel title="Backups" side={!app && <input className="inp" style={{ width: 180 }} aria-label="Filter backups" placeholder="Filter by name" value={find} onChange={(e) => setFind(e.target.value)} />}>
          {!points.length ? <div className="empty">No backups yet.</div> : <div className="scroll"><table style={{ minWidth: 660 }}><thead><tr><th>When</th>{!app && <th>What</th>}<th>Size</th><th>Where</th><th /></tr></thead><tbody>{points.slice(0, 200).map((p) => (
            <tr key={p.id}><td>{when(p.at)}<div className="mu sm">{why[p.why] ?? p.why}</div></td>{!app && <td><b>{p.name}</b></td>}<td className="sm">{bytes(p.bytes)}<div className="mu">{bytes(p.added)} new</div></td><td className="sm">{p.store}</td>
              <td className="end"><button className="btn sm" onClick={() => setPoint(p)}>Open</button></td></tr>
          ))}</tbody></table></div>}
          {points.length > 200 && <p className="pad mu sm">The newest 200 are shown.</p>}
        </Panel>
        {!app && <Panel title="Destinations" side={user.role === 'owner' && <button className="btn sm" onClick={() => setAdding(true)}><Icon name="plus" size={13} />Destination</button>}>{stores.map((s) => (
          <div className="line" key={s.id} style={{ alignItems: 'center' }}><span className="grow wrap"><b>{s.name}</b><div className="mono mu">{s.url}</div></span><span className="mu sm">about {bytes(s.used)}</span>{user.role === 'owner' && <><button className="btn sm" onClick={() => setKey(s)}>Recovery key</button><button className="btn sm dan" onClick={() => destroy('store.remove', String(s.id), reload)}>Remove…</button></>}</div>
        ))}</Panel>}
      </>}
      {adding && <StoreForm onClose={() => setAdding(false)} onDone={() => { setAdding(false); reload() }} />}
      {key && <KeyModal store={key} onClose={() => { setKey(null); reload() }} />}
      {plan && <PlanForm old={plan === 'new' ? undefined : plan} app={app} stores={stores} onClose={() => setPlan(null)} onDone={() => { setPlan(null); reload() }} />}
      {point && <PointModal p={point} servers={servers.data} onClose={() => setPoint(null)} reload={reload} />}
    </>
  )
}

function StoreForm({ onClose, onDone }: { onClose: () => void; onDone: () => void }) {
  const [f, set] = useState({ name: '', kind: 'r2', account: '', region: '', bucket: '', folder: '', endpoint: '', keyId: '', secret: '', password: '', code: '' })
  const [old, setOld] = useState(false)
  const act = useAction()
  const { toast } = useShell()
  const text = (k: keyof typeof f, more = {}) => <input className="inp mono" spellCheck={false} autoComplete="off" value={f[k]} onChange={(e) => set({ ...f, [k]: e.target.value })} {...more} />
  return (
    <Modal title="Add a backup destination" onClose={onClose}>
      <form className="col" onSubmit={(e) => { e.preventDefault(); act.run(async () => { await post('/backups/stores', { ...f, password: old ? f.password : '' }); toast('It works. The panel now backs itself up there every day.'); onDone() }) }}>
        <div className="fields">
          <Field label="Provider"><select className="inp" value={f.kind} onChange={(e) => set({ ...f, kind: e.target.value })}><option value="r2">Cloudflare R2</option><option value="spaces">DigitalOcean Spaces</option><option value="s3">Amazon S3</option><option value="b2">Backblaze B2</option><option value="wasabi">Wasabi</option><option value="other">Another S3 service</option></select></Field>
          <Field label="Name"><input className="inp" required maxLength={60} value={f.name} onChange={(e) => set({ ...f, name: e.target.value })} placeholder="R2 backups" /></Field>
        </div>
        <div className="fields">
          {f.kind === 'r2' ? <Field label="Cloudflare account ID">{text('account', { required: true })}</Field> : f.kind === 'other' ? <Field label="Endpoint">{text('endpoint', { required: true, placeholder: 'https://minio.example.com' })}</Field> : <Field label="Region">{text('region', { required: true, placeholder: f.kind === 'spaces' ? 'nyc3' : 'eu-central-1' })}</Field>}
          <Field label="Bucket" hint="It must exist already.">{text('bucket', { required: true })}</Field>
          <Field label="Folder" hint="Optional.">{text('folder')}</Field>
        </div>
        <div className="fields"><Field label="Access key ID">{text('keyId', { required: true })}</Field><Field label="Secret access key" hint="Give the key read and write on this bucket only.">{text('secret', { required: true, type: 'password' })}</Field></div>
        <Check on={old} set={setOld}>This place already holds backups from an earlier panel</Check>
        {old && <Field label="Its recovery key">{text('password', { required: true, type: 'password' })}</Field>}
        <Code2FA value={f.code} set={(code) => set({ ...f, code })} />
        <Err text={act.error} />
        <div><button className="btn pri" disabled={act.busy}>{act.busy ? 'Trying it…' : 'Test and add'}</button></div>
      </form>
    </Modal>
  )
}

function KeyModal({ store, onClose }: { store: Store; onClose: () => void }) {
  const [code, setCode] = useState('')
  const [key, setKey] = useState('')
  const act = useAction()
  return (
    <Modal title={`Recovery key of ${store.name}`} onClose={onClose}>
      {!key ? <form className="col" onSubmit={(e) => { e.preventDefault(); act.run(async () => setKey((await post<{ key: string }>(`/backups/stores/${store.id}/key`, { code })).key)) }}>
        <span className="mu">This key opens every backup there, including the panel's own. Keep it in a password manager.</span><Code2FA value={code} set={setCode} /><Err text={act.error} /><div><button className="btn pri" disabled={act.busy}>Show the key</button></div>
      </form> : <><Copy text={key} /><Err text={act.error} /><div className="row"><button className="btn pri" onClick={() => act.run(async () => { await post(`/backups/stores/${store.id}/key`, { saved: true }); onClose() })}>I saved it</button></div></>}
    </Modal>
  )
}

function PlanForm({ old, app, stores, onClose, onDone }: { old?: Plan; app?: One; stores: Store[]; onClose: () => void; onDone: () => void }) {
  const { data: apps } = useData<App[]>(old || app ? null : '/apps')
  const { data: dockers } = useData<DockerApp[]>(old || app ? null : '/docker')
  const { data: mail } = useData<MailServer[]>(old || app ? null : '/mail')
  const { data: servers } = useData<Server[]>(old || app ? null : '/servers')
  const [what, setWhat] = useState(old ? `${old.kind}:${old.appId || old.serverId}` : app ? `${app.kind}:${app.id}` : '')
  const [f, set] = useState({ storeId: old?.storeId ?? stores[0].id, every: old?.every ?? ('daily' as Every), paused: old?.paused ?? false })
  const start = localTime(old?.atHour ?? 20, old?.every ?? 'daily')
  const [day, setDay] = useState(old?.every === 'weekly' ? start.day : 0)
  const [hour, setHour] = useState((old?.atHour ?? 20) % 24)
  const [keep, setKeep] = useState<Keep>(old?.keep ?? { last: 3, daily: 7, weekly: 4, monthly: 6 })
  const act = useAction()
  const hours = Array.from({ length: 24 }, (_, h) => ({ h, ...localTime(h, 'daily') })).sort((a, b) => a.mins - b.mins)
  const save = async () => {
    const [kind, id] = what.split(':')
    let atHour = f.every === 'hourly' ? 0 : f.every === '6h' ? hour % 6 : hour
    if (f.every === 'weekly') atHour = Array.from({ length: 7 }, (_, d) => d * 24 + hour).find((x) => localTime(x, 'weekly').day === day)!
    await api('PUT', '/backups/plan', { ...f, kind, appId: kind === 'app' || kind === 'docker' || kind === 'db' ? +id : 0, serverId: kind === 'mail' || kind === 'server' ? id : '', atHour, keep })
    onDone()
  }
  const num = (k: keyof Keep, label: string) => <Field label={label}><input className="inp" type="number" min={k === 'last' ? 1 : 0} max={1000} required value={keep[k]} onChange={(e) => setKeep({ ...keep, [k]: +e.target.value })} /></Field>
  return (
    <Modal title={old ? `Schedule for ${old.name}` : 'New schedule'} onClose={onClose}>
      <form className="col" onSubmit={(e) => { e.preventDefault(); act.run(save) }}>
        {!old && !app && <Field label="Back up"><select className="inp" required value={what} onChange={(e) => setWhat(e.target.value)}><option value="">Pick one</option>
          <optgroup label="Apps, with their databases">{apps?.filter((a) => !a.deleted).map((a) => <option key={a.id} value={`app:${a.id}`}>{a.name} ({a.environment})</option>)}</optgroup>
          {!!dockers?.length && <optgroup label="Docker apps, with volumes and databases">{dockers.map((a) => <option key={a.id} value={`docker:${a.id}`}>{a.project} on {a.server} ({a.environment})</option>)}</optgroup>}
          {!!mail?.some((m) => m.host) && <optgroup label="Mailboxes">{mail.filter((m) => m.host).map((m) => <option key={m.serverId} value={`mail:${m.serverId}`}>Mail on {m.server}</option>)}</optgroup>}
          {!!servers?.length && <optgroup label="Server settings: web server, PHP, firewall, SSH, certificates">{servers.filter((s) => s.enrolled && !s.destroyed && s.hello.mode !== 'watch').map((s) => <option key={s.id} value={`server:${s.id}`}>Settings of {s.name}</option>)}</optgroup>}
          <option value="panel:">This panel</option></select></Field>}
        <div className="fields">
          <Field label="To"><select className="inp" value={f.storeId} disabled={!!old} onChange={(e) => set({ ...f, storeId: +e.target.value })}>{stores.map((s) => <option key={s.id} value={s.id}>{s.name}</option>)}</select></Field>
          <Field label="How often"><select className="inp" value={f.every} onChange={(e) => set({ ...f, every: e.target.value as Every })}><option value="hourly">Every hour</option><option value="6h">Every 6 hours</option><option value="daily">Every day</option><option value="weekly">Every week</option></select></Field>
          {f.every === 'weekly' && <Field label="Day"><select className="inp" value={day} onChange={(e) => setDay(+e.target.value)}>{DAYS.map((d, i) => <option key={d} value={i}>{d}</option>)}</select></Field>}
          {f.every !== 'hourly' && <Field label={f.every === '6h' ? 'Counted from' : 'At'} hint="Your time"><select className="inp" value={hour} onChange={(e) => setHour(+e.target.value)}>{hours.map((h) => <option key={h.h} value={h.h}>{h.time}</option>)}</select></Field>}
        </div>
        <div className="fields" style={{ gridTemplateColumns: 'repeat(4, minmax(0, 1fr))' }}>{num('last', 'Keep latest')}{num('daily', 'Daily')}{num('weekly', 'Weekly')}{num('monthly', 'Monthly')}</div>
        <span className="mu sm">After each run, older backups that fit none of these are cleared. A backup made by hand is cleared the same way.</span>
        <Check on={f.paused} set={(paused) => set({ ...f, paused })}>Paused</Check>
        <Err text={act.error} /><div><button className="btn pri" disabled={act.busy}>Save</button></div>
      </form>
    </Modal>
  )
}

function PointModal({ p, servers, onClose, reload }: { p: Point; servers: Server[] | null; onClose: () => void; reload: () => void }) {
  const { destroy, watch } = useShell()
  const act = useAction()
  const { data: apps } = useData<App[]>('/apps')
  const { data: products } = useData<Product[]>('/products')
  const [mode, setMode] = useState<'' | 'copy' | 'recover' | 'box' | 'docker'>('')
  const [f, set] = useState({ name: `${p.name}-copy`.slice(0, 28), productId: 0, serverId: '', environment: 'staging', host: '' })
  const [box, setBox] = useState(p.detail.boxes?.[0] ?? '')
  const app = apps?.find((a) => a.id === p.appId && !a.deleted)
  const home = servers?.find((s) => s.id === (app?.serverId ?? p.serverId))
  const lost = !!app && !!home?.destroyed
  const over = (part: string) => { onClose(); destroy('backup.restore', `${p.id}:${part}`, reload) }
  const dk = p.kind === 'docker' ? p.detail.docker : undefined
  const dock = (part: string) => { onClose(); destroy('docker.restore', `${p.id}:${part}`, reload) }
  const hasDB = !!p.detail.dbs?.length
  return (
    <Modal title={`${p.name}, ${when(p.at)}`} onClose={onClose}>
      <span className="mu">{bytes(p.bytes)} in {p.store}, made {why[p.why] ?? p.why}.{hasDB && ` With ${p.detail.dbs!.map((d) => d.name).join(', ')}.`}</span>
      {p.kind === 'panel' && <div className="note">This is the panel's own database, with all settings and keys. It's brought back from a terminal, with the recovery key; the README has the steps.</div>}
      {p.kind === 'server' && <><div className="note">These are the settings files of the server, with its keys, and a list of its installed packages. Take what you need from the download. Nothing is put back by itself, because old settings on a changed server can stop it.</div><div><a className="btn" href={`/api/backups/${p.id}/download?part=files`} download>Download (.zip)</a></div></>}
      {mode === '' && p.kind === 'app' && <>
        {app && !lost && <div className="col tight"><b>Put it back over the live app</b><span className="mu sm">What is there now is backed up first.</span><div className="row"><button className="btn dan" onClick={() => over('all')}>Everything…</button>{hasDB && <><button className="btn" onClick={() => over('files')}>Files only…</button><button className="btn" onClick={() => over('data')}>Database only…</button></>}{p.env && <button className="btn" onClick={() => { onClose(); destroy('env.restore', `backup:${p.id}`, reload) }}>Env vars only…</button>}</div></div>}
        {lost && <div className="note wa row between"><span className="grow">The server of this app was destroyed.</span><button className="btn sm pri" onClick={() => setMode('recover')}>Bring it back on another server</button></div>}
        <div className="col tight"><b>Restore as a new app</b><span className="mu sm">Next to the live one, on any server. Good for trying things out.</span><div><button className="btn" onClick={() => { set({ ...f, productId: app?.productId ?? products?.[0]?.id ?? 0, serverId: lost ? '' : home?.id ?? '' }); setMode('copy') }}>Restore as a copy</button></div></div>
        <div className="col tight"><b>Download</b><div className="row"><a className="btn" href={`/api/backups/${p.id}/download?part=files`} download>Files (.zip)</a>{p.detail.dbs?.map((d) => <a key={d.name} className="btn" href={`/api/backups/${p.id}/download?part=${d.name}`} download>{d.name} (.sql)</a>)}</div></div>
      </>}
      {p.detail.own && <>
        <div className="col tight"><b>Put it back over the live database</b><span className="mu sm">What is there now is backed up first.</span><div><button className="btn dan" onClick={() => { onClose(); destroy('db.restore', String(p.id), reload) }}>Restore {p.detail.own.name}…</button></div></div>
        <div className="col tight"><b>Restore as a new database</b><span className="mu sm">Next to the live one or on another server: open the Databases tab of the server, or the Databases panel of its Docker app, and press Restore a backup.</span></div>
        <div className="col tight"><b>Download</b><div><a className="btn" href={`/api/backups/${p.id}/download?part=files`} download>{p.detail.own.engine === 'mongo' ? 'For mongorestore (.zip)' : 'As SQL (.sql)'}</a></div></div>
      </>}
      {mode === '' && dk && <>
        <span className="mu sm">{[dk.version && `Version ${dk.version}`, dk.dbs?.length && `databases in ${dk.dbs.map((d) => d.service).join(', ')}`, dk.volumes?.length && `volumes ${dk.volumes.map((v) => v.name).join(', ')}`].filter(Boolean).join(' · ')}</span>
        <div className="col tight"><b>Put it back over the live app</b><span className="mu sm">What is there now is backed up first. The app is off while its data is put back.</span><div className="row"><button className="btn dan" onClick={() => dock('all')}>Everything…</button><button className="btn" onClick={() => dock('files')}>Compose file, .env and version only…</button>{!!(dk.dbs?.length || dk.volumes?.length) && <button className="btn" onClick={() => dock('data')}>Data only…</button>}</div></div>
        <div className="col tight"><b>Bring it up on another server</b><span className="mu sm">With its .env, data and version. Docker is installed there if needed. For private images, log in to the registry there first.</span><div><button className="btn" onClick={() => { set({ ...f, serverId: '', environment: 'production' }); setMode('docker') }}>Pick a server</button></div></div>
        <div className="col tight"><b>Download</b><div><a className="btn" href={`/api/backups/${p.id}/download?part=files`} download>Everything (.zip)</a></div></div>
      </>}
      {mode === 'docker' && <form className="col" onSubmit={(e) => { e.preventDefault(); act.run(async () => { const j = await post<Job>(`/backups/${p.id}/docker`, { serverId: f.serverId, environment: f.environment }); onClose(); watch(j.id) }) }}>
        <div className="note wa">The copy starts with the same .env. If the first one still runs, both would work with the same outside services, such as payment and message accounts.</div>
        <div className="fields"><ServerSelect servers={servers} value={f.serverId} set={(serverId) => set({ ...f, serverId })} /><Field label="Environment"><select className="inp" value={f.environment} onChange={(e) => set({ ...f, environment: e.target.value })}><option value="production">Production</option><option value="staging">Staging</option></select></Field></div>
        <div className="row"><button className="btn pri" disabled={act.busy}>Bring it up</button><button type="button" className="btn" onClick={() => setMode('')}>Back</button></div>
      </form>}
      {mode === '' && p.kind === 'mail' && !!p.detail.boxes?.length && <form className="col" onSubmit={(e) => { e.preventDefault(); onClose(); destroy('mail.restore', `${p.id}:${box}`) }}>
        <Field label="Bring back the mail of" hint="The mailbox goes back to how it was then. Its present mail is kept in the server's trash for 7 days."><select className="inp" value={box} onChange={(e) => setBox(e.target.value)}>{p.detail.boxes.map((b) => <option key={b}>{b}</option>)}</select></Field><div><button className="btn pri" disabled={act.busy}>Restore mail…</button></div>
      </form>}
      {mode === 'copy' && <form className="col" onSubmit={(e) => {
        e.preventDefault()
        act.run(async () => {
          const domain = f.host ? { host: f.host, kind: 'app', dns: 'auto', noIndex: f.environment === 'staging' } : undefined
          const r = await post<{ id: number; job: Job }>(`/backups/${p.id}/copy`, { name: f.name, productId: f.productId, serverId: f.serverId, environment: f.environment, domain })
          onClose(); go(`/apps/${r.id}`); watch(r.job.id)
        })
      }}>
        <div className="fields">
          <Field label="Name of the copy"><input className="inp mono" required maxLength={28} value={f.name} onChange={(e) => set({ ...f, name: e.target.value })} /></Field>
          <ServerSelect servers={servers} value={f.serverId} set={(serverId) => set({ ...f, serverId })} />
          <Field label="Product"><select className="inp" required value={f.productId || ''} onChange={(e) => set({ ...f, productId: +e.target.value })}><option value="">Pick one</option>{products?.map((x) => <option key={x.id} value={x.id}>{x.name}</option>)}</select></Field>
          <Field label="Environment"><select className="inp" value={f.environment} onChange={(e) => set({ ...f, environment: e.target.value })}><option value="staging">Staging</option><option value="production">Production</option></select></Field>
        </div>
        <Field label="Domain" hint={p.detail.spec?.kind === 'wordpress' ? 'Needed for WordPress; its links are rewritten to it.' : 'Optional.'}><input className="inp mono" required={p.detail.spec?.kind === 'wordpress'} value={f.host} onChange={(e) => set({ ...f, host: e.target.value })} placeholder="copy.example.com" /></Field>
        <div className="row"><button className="btn pri" disabled={act.busy}>Restore as a copy</button><button type="button" className="btn" onClick={() => setMode('')}>Back</button></div>
      </form>}
      {mode === 'recover' && <form className="col" onSubmit={(e) => { e.preventDefault(); act.run(async () => { const j = await post<Job>(`/backups/${p.id}/recover`, { serverId: f.serverId }); onClose(); watch(j.id) }) }}>
        <span className="mu">The app moves to the server you pick, with its env vars, files, database and domains.</span><ServerSelect servers={servers} value={f.serverId} set={(serverId) => set({ ...f, serverId })} />
        <div className="row"><button className="btn pri" disabled={act.busy}>Bring it back</button><button type="button" className="btn" onClick={() => setMode('')}>Back</button></div>
      </form>}
      <Err text={act.error} />
      <div className="row" style={{ borderTop: '1px solid var(--bd)', paddingTop: 14 }}><button className="btn sm dan" onClick={() => { onClose(); destroy('backup.delete', String(p.id), reload) }}>Delete this backup…</button>{app && <Link href={`/apps/${app.id}`} className="sm">Open the app</Link>}</div>
    </Modal>
  )
}
