import { appState, tone } from '../dockerState'
import { useEffect, useRef, useState } from 'react'
import { ago, api, ApiError, bytes, go, post, useData, type DockerApp, type DockerContainer, type DockerImages, type DockerInfo, type DockerList, type DockerSpec, type Env, type Job, type Product, type Server } from '../api'
import { Check, Code2FA, Err, Field, Icon, Link, LiveLog, Loading, Modal, Panel, Tone, revealWithCode, useAction, useAdmin, useShell } from '../ui'
import { BackupsPage } from './Backups'
import { ServerDatabases } from './Browse'
import { EnvBackup } from './EnvBackup'
import { parseEnv } from './EnvEditor'
import { ServerFiles } from './ServerFiles'

const at = (n: number) => new Date(n * 1000).toLocaleString([], { dateStyle: 'medium', timeStyle: 'short' })

/** The Docker tab of a server. */
export function DockerTab({ s, watching }: { s: Server; watching: boolean }) {
  const { attempt, destroy, watch } = useShell()
  const base = `/servers/${s.id}/docker`
  const { data, error, reload } = useData<{ list: DockerList; saved: DockerApp[] }>(base, ['job'])
  const [open, setOpen] = useState<'' | 'new' | 'login'>('')
  const [log, setLog] = useState('')
  const [db, setDB] = useState(false)
  const [files, setFiles] = useState('')
  const admin = useAdmin()
  if (!data) return <Panel title="Docker"><Loading error={error} retry={reload} /></Panel>
  const { list, saved } = data
  if (!list.docker) return (
    <Panel title="Docker"><div className="empty"><b style={{ color: 'var(--fg)' }}>Docker isn't running on this server</b><span>Apps from Git and WordPress don't need it. Install it only for an app that comes as a compose file with ready-made images.</span>
      <button className="btn" disabled={watching} onClick={() => attempt(async () => watch((await post<Job>(`${base}-install`)).id))}>Install Docker</button></div></Panel>
  )
  const gone = saved.filter((x) => !list.apps.some((a) => a.project === x.project))
  return (
    <>
      <Panel title="Docker apps" side={!watching && list.compose && <><button className="btn sm" onClick={() => setOpen('login')}>Registry login</button><button className="btn sm" onClick={() => setOpen('new')}><Icon name="plus" size={13} />Docker app</button></>}>
        {!list.apps.length && !gone.length ? <div className="empty">No app with a compose file runs here yet.</div> : <div className="scroll"><table style={{ minWidth: 620 }}><thead><tr><th>App</th><th>State</th><th>Memory</th><th>Folder</th></tr></thead><tbody>
          {list.apps.map((a) => {
            const [t, w] = appState(a.containers), k = saved.find((x) => x.project === a.project)
            return <tr key={a.project}><td><Link href={`/servers/${s.id}/docker/${a.project}`}><b>{a.project}</b></Link>{k && <div className="mu sm">{k.product && `${k.product} · `}{k.environment}</div>}</td><td><Tone level={t}>{w}</Tone></td><td className="sm">{bytes(a.containers.reduce((n, c) => n + c.memory, 0))}</td><td className="mono mu wrap">{a.dir}</td></tr>
          })}
          {gone.map((a) => <tr key={a.project}><td><Link href={`/servers/${s.id}/docker/${a.project}`}><b>{a.project}</b></Link><div className="mu sm">{a.environment}</div></td><td><Tone level="">Not started</Tone></td><td /><td className="mono mu wrap">{a.spec.dir}</td></tr>)}
        </tbody></table></div>}
        <p className="pad mu sm">Docker {list.docker} of this server. {!list.compose ? "docker compose doesn't work here, so apps can be looked at and restarted but not deployed." : ''}</p>
        {!list.compose && !watching && <div className="pad" style={{ paddingTop: 0 }}><button className="btn sm" onClick={() => attempt(async () => watch((await post<Job>(`${base}-install`)).id))}>Install Compose</button></div>}
      </Panel>
      {list.others.length > 0 && <Panel title="Other containers" side={<><span className="mu sm">Started without a compose file</span>{admin && <button className="btn sm" aria-expanded={db} onClick={() => setDB(!db)}>{db ? 'Hide databases' : 'Databases'}</button>}</>}>
        <Containers list={list.others} base={`${base}/-`} watching={watching} reload={reload} onLog={setLog} onFiles={admin ? (c) => setFiles(files === c.name ? '' : c.name) : undefined} onStop={(c) => destroy('docker.stop', `${s.id}::${c.name}`, reload)} />
      </Panel>}
      {db && list.others.length > 0 && <ServerDatabases docker base={`${base}/-`} server={s.name} watching={watching} />}
      {files && <ServerFiles key={files} base={`${base}/-`} name={files} container={files} />}
      <Images s={s} watching={watching} />
      {log && <Modal title={`Log of ${log}`} onClose={() => setLog('')} wide><LiveLog url={`/api${base}/-/logs?target=${encodeURIComponent(log)}`} /></Modal>}
      {open === 'new' && <NewDocker s={s} base={base} onClose={() => setOpen('')} />}
      {open === 'login' && <Login base={base} name={s.name} onClose={() => setOpen('')} />}
    </>
  )
}

function Images({ s, watching }: { s: Server; watching: boolean }) {
  const { destroy } = useShell()
  const admin = useAdmin()
  const [open, setOpen] = useState(false)
  const { data, error, reload } = useData<DockerImages>(open ? `/servers/${s.id}/docker-images` : '', ['job'])
  const old = data?.images.filter((x) => !x.keep) ?? []
  const kept = data?.images.filter((x) => x.keep) ?? []
  return (
    <Panel title="Images" side={open && data && admin && (old.length > 0 || data.cache > 0) && <button className="btn sm dan" disabled={watching} onClick={() => destroy('docker.images', s.id, reload)}>Remove old images…</button>}>
      {!open ? <div className="pad row between"><span className="grow mu" style={{ minWidth: 220 }}>Every deploy leaves the images of the version before on the disk.</span><button className="btn" onClick={() => setOpen(true)}>Look for old images</button></div>
        : !data ? <Loading error={error} retry={reload} /> : <>
          <p className="pad mu">{old.length ? `${old.length} of ${data.images.length} images can go, up to ${bytes(old.reduce((n, x) => n + x.bytes, 0))}. Images share parts, so less may come free.` : 'Every image is in use or kept for going back.'}{data.cache > 0 && ` Building images here left ${bytes(data.cache)} more.`}</p>
          {data.images.length > 0 && <div className="scroll"><table style={{ minWidth: 620 }}><thead><tr><th>Image</th><th>Size</th><th>Built</th><th /></tr></thead><tbody>{[...old, ...kept].map((x) => (
            <tr key={x.id}><td className="mono wrap">{x.names.join(', ') || x.id.replace('sha256:', '').slice(0, 12)}</td><td className="sm">{bytes(x.bytes)}</td><td className="sm">{ago(x.at)}</td><td className="sm mu">{x.keep || <Tone level="wa">Can go</Tone>}{!x.keep && x.local && <div>Not from a registry</div>}</td></tr>
          ))}</tbody></table></div>}
        </>}
    </Panel>
  )
}

function Containers({ list, base, watching, reload, onLog, onFiles, onStop }: { list: DockerContainer[]; base: string; watching: boolean; reload: () => void; onLog: (target: string) => void; onFiles?: (c: DockerContainer) => void; onStop: (c: DockerContainer) => void }) {
  const { attempt } = useShell()
  const [busy, setBusy] = useState('')
  const act = (c: DockerContainer, action: string) => { setBusy(c.name); attempt(() => post(`${base}/action`, { target: c.name, action }), action === 'start' ? 'Started.' : 'Restarted.').then(() => { setBusy(''); reload() }) }
  return (
    <div className="scroll"><table style={{ minWidth: 720 }}><thead><tr><th>Container</th><th>State</th><th>Memory</th><th>Ports</th><th /></tr></thead><tbody>{list.map((c) => (
      <tr key={c.id}><td><b>{c.service || c.name}</b><div className="mono mu wrap">{c.image}</div></td>
        <td><Tone level={busy === c.name ? 'run' : tone(c)}><span className="sm">{c.status}</span></Tone></td><td className="sm">{c.memory > 0 && bytes(c.memory)}</td><td className="mono">{c.ports?.join(', ')}</td>
        <td className="end"><span className="row" style={{ justifyContent: 'flex-end', flexWrap: 'nowrap' }}><button className="btn sm" onClick={() => onLog(c.service || c.name)}>Log</button>
          {onFiles && c.state === 'running' && <button className="btn sm" onClick={() => onFiles(c)}>Files</button>}
          {c.state === 'running' || c.state === 'restarting' ? <><button className="btn sm" disabled={watching || !!busy} onClick={() => act(c, 'restart')}>Restart</button><button className="btn sm dan" disabled={watching || !!busy} onClick={() => onStop(c)}>Stop…</button></> : <button className="btn sm" disabled={watching || !!busy} onClick={() => act(c, 'start')}>Start</button>}</span></td></tr>
    ))}</tbody></table></div>
  )
}

const SECTIONS = [['', 'Overview'], ['logs', 'Logs'], ['db', 'Databases'], ['files', 'Files'], ['env', 'Env vars'], ['file', 'Compose file'], ['backups', 'Backups'], ['settings', 'Deploy settings']]

export function DockerPage({ sid, project, tab }: { sid: string; project: string; tab: string }) {
  const { destroy } = useShell()
  const base = `/servers/${sid}/docker/${project}`
  const admin = useAdmin()
  const { data, error, reload } = useData<{ info: DockerInfo; app: DockerApp | null; server: Server }>(base, ['job', 'server'])
  const [target, setTarget] = useState('')
  const [inside, setInside] = useState('')
  if (!data) return <><Link href={`/servers/${sid}/docker`} className="sm">← Docker on this server</Link><Loading error={error} retry={reload} /></>
  const { info, app, server: s } = data
  const watching = s.hello.mode === 'watch'
  const [t, w] = appState(info.containers, info.versionConflict, info.missingServices)
  const logOf = (x: string) => { setTarget(x); go(`${base}/logs`) }
  return (
    <>
      <div className="row between">
        <div className="col tight">
          <Link href={`/servers/${sid}/docker`} className="sm">← Docker on {s.name}</Link>
          <div className="row"><h1>{project}</h1><span className="chip"><span className={`dot ${t}`} />{w}</span>{app && <span className="chip">{app.environment}</span>}{watching && <span className="chip wa">Watch-only</span>}</div>
          <div className="mono mu wrap">{info.dir}{info.version && ` · version ${info.version}`}{app?.product && <> · <Link href={`/products/${app.productId}`}>{app.product}</Link></>}</div>
        </div>
      </div>
      {watching && <div className="note">{s.name} is watch-only, so you can look at everything here but not change it. Allow changes on <Link href={`/servers/${sid}`}>its page</Link>.</div>}
      {info.versionConflict && <div className="note wa">The containers disagree on the release. Check each image before deploying or going back.</div>}
      {!!info.missingServices?.length && <div className="note wa">Missing required containers for {info.missingServices.join(', ')}. Check the service and replica counts in Compose.</div>}
      {info.problem && <div className="note wa">The compose file can't be used: {info.problem}. Status, logs and restarts still work.</div>}
      <nav className="tabs" aria-label="App sections">{SECTIONS.filter(([k]) => k !== 'db' && k !== 'files' || admin).map(([k, l]) => <Link key={k} href={`${base}${k && '/' + k}`} className={tab === k ? 'on' : ''} aria-current={tab === k ? 'page' : undefined}>{l}</Link>)}</nav>
      {tab === '' && <>
        {!info.problem && <Deploy key={app ? 'saved' : 'new'} base={base} info={info} app={app} watching={watching} />}
        <Panel title="Containers" side={!!info.containers.length && <>
          <Whole base={base} watching={watching} reload={reload} />
          <button className="btn sm dan" disabled={watching} onClick={() => destroy('docker.stop', `${sid}:${project}:`, reload)}>Stop all…</button></>}>
          {info.containers.length ? <Containers list={info.containers} base={base} watching={watching} reload={reload} onLog={logOf} onFiles={admin ? (c) => { setInside(c.name); go(`${base}/files`) } : undefined} onStop={(c) => destroy('docker.stop', `${sid}:${project}:${c.name}`, reload)} /> : <div className="empty">Nothing was started yet. Deploy it above.</div>}
        </Panel>
        {info.containers.some((c) => c.ports?.length) && <p className="mu sm">To give a port its own domain with HTTPS, <Link href="/domains">add a domain</Link> and point it to that port. Leave that out if the app has its own web server on ports 80 and 443.</p>}
        {app && <Panel title="Danger zone"><div className="pad row between"><span className="grow mu" style={{ minWidth: 220 }}>{app.spec.dir.startsWith('/srv/iwos/docker/') ? 'Stops the app and moves its folder to the trash. Its volumes stay.' : 'This app was here before the panel, so the panel can only forget how to deploy it.'}</span>
          <button className="btn dan" onClick={() => destroy('docker.remove', `${sid}:${project}`, () => go(`/servers/${sid}/docker`))}>{app.spec.dir.startsWith('/srv/iwos/docker/') ? 'Delete…' : 'Forget settings…'}</button></div></Panel>}
      </>}
      {tab === 'logs' && <Panel title="Logs" side={<select className="inp" aria-label="Container" value={target} onChange={(e) => setTarget(e.target.value)}><option value="">All containers</option>{info.containers.map((c) => <option key={c.id} value={c.service || c.name}>{c.service || c.name}</option>)}</select>}>
        <LiveLog key={target} url={`/api${base}/logs?target=${encodeURIComponent(target)}`} /></Panel>}
      {tab === 'db' && <ServerDatabases docker base={base} server={s.name} watching={watching} />}
      {tab === 'files' && admin && <InsideFiles base={base} list={info.containers} name={inside} set={setInside} />}
      {tab === 'env' && <EnvFile base={base} server={sid} project={project} watching={watching || !admin} />}
      {tab === 'file' && <ComposeFile base={base} watching={watching} />}
      {tab === 'settings' && (info.problem && !app ? <div className="empty">The compose file has to work first.</div> : <Settings key={JSON.stringify(app)} base={base} info={info} app={app} onSaved={reload} />)}
      {tab === 'backups' && <>
        <div className="note col tight">
          <span>A backup holds {info.dir}{!!info.databases.length && `, dumps of the databases in ${info.databases.join(', ')}`}{!!info.volumes.length && ' and the other volumes'}.</span>
          {!!info.outside.length && <span>Not in it, because it is outside the app's folder: <span className="mono">{info.outside.join(', ')}</span></span>}
        </div>
        {app ? <BackupsPage docker={app} /> : <div className="empty">Save the <Link href={`${base}/settings`}>deploy settings</Link> first; a backup needs them to bring the app back.</div>}
      </>}
    </>
  )
}

function InsideFiles({ base, list, name, set }: { base: string; list: DockerContainer[]; name: string; set: (n: string) => void }) {
  const up = list.filter((c) => c.state === 'running')
  const c = up.find((x) => x.name === name) ?? up[0]
  if (!c) return <div className="empty">No container of this app is running. Its files can be looked at while it runs.</div>
  return (
    <>
      {up.length > 1 && <div><select className="inp" aria-label="Container" value={c.name} onChange={(e) => set(e.target.value)}>{up.map((x) => <option key={x.id} value={x.name}>{x.name}</option>)}</select></div>}
      <ServerFiles key={c.name} base={base} name={c.service || c.name} container={c.name} />
    </>
  )
}

function Whole({ base, watching, reload }: { base: string; watching: boolean; reload: () => void }) {
  const { attempt } = useShell()
  const [busy, setBusy] = useState(false)
  return <button className="btn sm" disabled={watching || busy} onClick={() => { setBusy(true); attempt(() => post(`${base}/action`, { action: 'restart' }), 'Restarted.').then(() => { setBusy(false); reload() }) }}>{busy ? 'Restarting…' : 'Restart all'}</button>
}

function Deploy({ base, info, app, watching }: { base: string; info: DockerInfo; app: DockerApp | null; watching: boolean }) {
  const { attempt, watch } = useShell()
  const [version, setVersion] = useState('')
  if (!app) return <Panel title="Deploy"><div className="pad row between"><span className="grow mu" style={{ minWidth: 220 }}>Look over how new versions go live. The panel has read most of it from the compose file and what runs now.</span><Link className="btn pri" href={`${base}/settings`}>Set up deploys</Link></div></Panel>
  const s = app.spec
  const run = (body: object) => attempt(async () => watch((await post<Job>(`${base}/deploy`, body)).id))
  const steps = s.script ? `Runs ${s.script} and verifies the active services${s.health ? ` and ${s.health}` : ''}.` : `Pulls the images${s.migrate ? `, runs ${s.migrate}` : ''}, restarts what changed and checks ${s.health || 'the containers'}. If that fails, the version from before comes back.`
  return (
    <Panel title="Deploy" side={info.version && <span className="chip">Image tag {info.version}</span>}>
      <form className="pad col" onSubmit={(e) => { e.preventDefault(); run({ version }) }}>
        {s.versionVar ? <div className="row" style={{ alignItems: 'flex-end' }}><Field label="Version" hint="The tag your build gave the images."><input className="inp mono" style={{ width: 300, maxWidth: '100%' }} required spellCheck={false} value={version} onChange={(e) => setVersion(e.target.value)} placeholder={info.version || '1.4.2'} /></Field></div> : <span className="mu">The compose file names fixed versions, so this fetches the newest images under those names.</span>}
        <span className="mu sm">{steps} The app can be off for a few seconds while its containers are replaced.</span>
        <div className="row"><button className="btn pri" disabled={watching}><Icon name="play" size={13} />{s.versionVar ? 'Deploy' : 'Update'}</button>{s.back && <button type="button" className="btn" disabled={watching} title={`Runs ${s.back}`} onClick={() => run({ back: -1 })}>Go back to the version before</button>}</div>
      </form>
      {!!info.history.length && <div className="scroll"><table><thead><tr><th>Version</th><th>Deployed</th><th /></tr></thead><tbody>{info.history.slice(0, 10).map((h, i) => (
        <tr key={h.at}><td className="mono wrap">{h.version || 'newest images'}</td><td className="sm">{h.seen ? 'before the panel' : ago(h.at)}</td><td className="end">{h.version && (h.version === info.version ? i === info.history.findIndex((x) => x.version === info.version) && <span className="chip">Current tag</span> : <button className="btn sm" disabled={watching} onClick={() => run({ version: h.version, back: h.at })}>{s.script ? 'Deploy this again' : 'Go back to this'}</button>)}</td></tr>
      ))}</tbody></table>{!s.script && s.migrate && <p className="pad mu sm">Going back changes the containers only. Database changes that {s.migrate} made stay.</p>}</div>}
    </Panel>
  )
}

function Settings({ base, info, app, onSaved }: { base: string; info: DockerInfo; app: DockerApp | null; onSaved: () => void }) {
  const { toast } = useShell()
  const { data: products } = useData<Product[]>('/products')
  const [s, set] = useState<DockerSpec>(app?.spec ?? { ...info.suggest, health: info.suggest.health ?? '' })
  const [productId, setProduct] = useState(app?.productId ?? 0)
  const [environment, setEnv] = useState<Env | ''>(app?.environment ?? '')
  const [vars, setVars] = useState(s.vars.map((v) => `${v.key}=${v.value}`).join('\n'))
  const act = useAction()
  const up = (p: Partial<DockerSpec>) => set({ ...s, ...p })
  const own = !!s.script
  return (
    <Panel title="Deploy settings" side={!app && <span className="chip wa">Not saved yet</span>}>
      <form className="pad col" onSubmit={(e) => { e.preventDefault(); act.run(async () => {
        await api('PUT', base, { productId, environment, spec: { ...s, vars: [...parseEnv(vars)].map(([key, value]) => ({ key, value })) } })
        toast('Saved. Nothing on the server changed.'); onSaved(); if (!app) go(base)
      }) }}>
        <div className="fields">
          <Field label="Product"><select className="inp" value={productId} onChange={(e) => setProduct(+e.target.value)}><option value={0}>None</option>{products?.map((p) => <option key={p.id} value={p.id}>{p.name}</option>)}</select></Field>
          <Field label="Environment"><select className="inp" required value={environment} onChange={(e) => setEnv(e.target.value as Env)}><option value="">Pick one</option><option value="production">Production</option><option value="staging">Staging</option></select></Field>
        </div>
        <div className="fields">
          <Field label="Variable with the version" hint="As the compose file has it in its image names. Empty if it names fixed versions."><input className="inp mono" spellCheck={false} value={s.versionVar} onChange={(e) => up({ versionVar: e.target.value.trim() })} placeholder="APP_TAG" /></Field>
          <Field label="Other variables for Compose" hint="One NAME=value per line, only ones that aren't in .env. Secrets belong in .env."><textarea className="inp" rows={2} spellCheck={false} value={vars} onChange={(e) => setVars(e.target.value)} placeholder="APP_REGISTRY=ghcr.io/team" /></Field>
        </div>
        {(info.scripts.length > 0 || own) && <>
          <Check on={own} set={(on) => up(on ? { script: info.suggest.script || info.scripts[0], back: info.suggest.back ?? '' } : { script: '', back: '' })}>Deploy with the app's own script<span className="mu sm" style={{ display: 'block' }}>Best when something else, such as GitHub Actions, deploys with that script too: both then keep the same notes about versions. It gets the version as its argument and runs as the person who owns the file.</span></Check>
          {own && <div className="fields">
            <Field label="Script"><select className="inp mono" value={s.script} onChange={(e) => up({ script: e.target.value })}>{[...new Set([s.script!, ...info.scripts])].map((x) => <option key={x}>{x}</option>)}</select></Field>
            <Field label="Script for going back" hint="Gets its own button. It has to know itself which version ran before."><select className="inp mono" value={s.back ?? ''} onChange={(e) => up({ back: e.target.value })}><option value="">None</option>{[...new Set([...(s.back ? [s.back] : []), ...info.scripts])].map((x) => <option key={x}>{x}</option>)}</select></Field>
          </div>}
        </>}
        {!own && <Field label="Migrations" hint="This service runs once with the new version, before anything restarts. If it fails, nothing restarts."><select className="inp" value={s.migrate ?? ''} onChange={(e) => up({ migrate: e.target.value })}><option value="">None</option>{info.services.map((x) => <option key={x.name}>{x.name}</option>)}</select></Field>}
        <div className="fields">
          <Field label="Health check" hint="Use a local address that returns HTTP 2xx when ready. The panel also checks it after a script runs."><input className="inp mono" spellCheck={false} value={s.health ?? ''} onChange={(e) => up({ health: e.target.value.trim() })} placeholder="http://127.0.0.1:4000/health" /></Field>
          <Field label="Wait for it, seconds"><input className="inp" type="number" min={5} max={900} required value={s.healthSecs} onChange={(e) => up({ healthSecs: +e.target.value })} /></Field>
        </div>
        {info.services.some((x) => x.build && !x.image) && <div className="note wa">Some services are built from source and have no image name. The panel doesn't build images on servers, so it can't update those.</div>}
        <Err text={act.error} /><div><button className="btn pri" disabled={act.busy}>Save</button></div>
      </form>
    </Panel>
  )
}

interface Line { id: number; key: string; value: string; old: boolean; touched: boolean; gone: boolean }
let nextId = 1

function EnvFile({ base, server, project, watching }: { base: string; server: string; project: string; watching: boolean }) {
  const { toast, watch } = useShell()
  const admin = useAdmin()
  const { data, error, reload } = useData<{ keys: string[]; sum: string; saves: number[] }>(`${base}/env`, ['job'])
  const [rows, setRows] = useState<Line[]>([])
  const [shown, setShown] = useState<Record<string, string> | null>(null)
  const [open, setOpen] = useState<'' | 'code' | 'import' | 'history' | 'backup'>('')
  const [text, setText] = useState('')
  const [code, setCode] = useState('')
  const [apply, setApply] = useState(true)
  const act = useAction()
  const hide = useRef(0)
  const sum = data?.sum
  useEffect(() => { if (data) { setRows(data.keys.map((key) => ({ id: nextId++, key, value: '', old: true, touched: false, gone: false }))); setShown(null) } }, [sum])
  useEffect(() => () => clearTimeout(hide.current), [])
  if (!data) return <Panel title="Env vars"><Loading error={error} retry={reload} /></Panel>
  const reveal = async (c: string) => {
    setShown(await revealWithCode(`${base}/env/reveal`, c)); setOpen(''); setCode('')
    clearTimeout(hide.current); hide.current = window.setTimeout(() => setShown(null), 5 * 60000)
  }
  const patch = (id: number, p: Partial<Line>) => setRows((l) => l.map((x) => (x.id === id ? { ...x, ...p } : x)))
  const changed = rows.filter((r) => (r.old ? r.gone || r.touched : r.key))
  const send = async (body: object) => { watch((await api<Job>('PUT', `${base}/env`, { ifSum: data.sum, apply, ...body })).id) }
  const save = () => act.run(async () => {
    const live = rows.filter((r) => !r.gone && r.key), dup = live.find((r, i) => live.findIndex((x) => x.key === r.key) !== i)
    if (dup) throw new Error(`${dup.key} is in the list twice.`)
    await send({ set: changed.filter((r) => !r.gone).map(({ key, value }) => ({ key, value })), unset: changed.filter((r) => r.gone).map((r) => r.key) })
  })
  const bring = () => {
    const vars = parseEnv(text)
    setRows((l) => {
      const next = [...l]
      for (const [key, value] of vars) {
        const i = next.findIndex((r) => r.key === key)
        if (i >= 0) next[i] = { ...next[i], value, touched: true, gone: false }; else next.push({ id: nextId++, key, value, old: false, touched: true, gone: false })
      }
      return next
    })
    setOpen(''); setText(''); toast(vars.size ? `${vars.size} read. Check them, then save.` : 'No variables found in that text.', !vars.size)
  }
  return (
    <Panel title="Env vars" side={admin && <>
      {data.saves.length > 0 && <button className="btn sm" onClick={() => setOpen('history')}>Earlier versions</button>}
      <button className="btn sm" onClick={() => setOpen('import')}>Import .env</button>
      <button className="btn sm" onClick={() => setOpen('backup')}>Back up</button>
      {data.keys.length > 0 && <button className="btn sm" onClick={() => {
        if (shown) return setShown(null)
        reveal('').catch((e) => (e instanceof ApiError && e.status === 403 ? setOpen('code') : toast(e.message, true)))
      }}>{shown ? 'Hide values' : 'Show values'}</button>}
    </>}>
      <p className="mu sm pad" style={{ paddingBottom: 4 }}>This is the app's .env on the server, which stays the only copy, so other tools that use it see the same. Comments and order are kept.</p>
      <div className="scroll"><table className="env"><thead><tr><th style={{ width: '34%' }}>Name</th><th>Value</th><th style={{ width: 90 }} /></tr></thead><tbody>
        {rows.map((r) => {
          const value = r.touched ? r.value : shown?.[r.key] ?? ''
          return (
            <tr key={r.id} style={r.gone ? { opacity: 0.5 } : undefined}>
              <td>{r.old ? <span className="mono wrap" style={r.gone ? { textDecoration: 'line-through' } : undefined}>{r.key}</span> : <input className="inp mono" aria-label="Name" placeholder="NAME" spellCheck={false} value={r.key} onChange={(e) => patch(r.id, { key: e.target.value.trim() })} />}</td>
              <td><textarea className="inp value" rows={Math.min(8, value.split('\n').length)} aria-label={`Value of ${r.key || 'the new variable'}`} spellCheck={false} autoComplete="off" disabled={r.gone || watching} value={value} placeholder={r.old && !r.touched && !shown ? '•••••••••••• (type to replace)' : ''} onChange={(e) => patch(r.id, { value: e.target.value, touched: true })} /></td>
              <td className="end"><button className="btn sm" disabled={watching} onClick={() => (r.old ? patch(r.id, { gone: !r.gone }) : setRows((l) => l.filter((x) => x.id !== r.id)))}>{r.gone ? 'Keep' : 'Remove'}</button></td>
            </tr>
          )
        })}
        {!rows.length && <tr><td colSpan={3} className="mu">Nothing set yet.</td></tr>}
      </tbody></table></div>
      <div className="pad col" style={{ borderTop: '1px solid var(--bd)' }}>
        <Err text={act.error} />
        <div className="row between"><button className="btn" disabled={watching} onClick={() => setRows([...rows, { id: nextId++, key: '', value: '', old: false, touched: false, gone: false }])}>Add variable</button>
          <div className="row"><label className="check"><input type="checkbox" checked={apply} onChange={(e) => setApply(e.target.checked)} />Restart what uses it now</label><button className="btn pri" disabled={watching || act.busy || !changed.length} onClick={save}>{changed.length ? `Save ${changed.length} ${changed.length === 1 ? 'change' : 'changes'}` : 'Save'}</button></div></div>
        <span className="mu sm">The app can be off for a few seconds. If it doesn't come up, the file is put back as it was.</span>
      </div>
      {open === 'backup' && <EnvBackup place={{ server, project }} readOnly={watching} onClose={() => setOpen('')} onDone={reload} />}
      {open === 'code' && <Modal title="Show values" onClose={() => setOpen('')}><form className="col" onSubmit={(e) => { e.preventDefault(); act.run(() => reveal(code)) }}><span className="mu">They stay visible for 5 minutes. This is written to the audit log.</span><Code2FA value={code} set={setCode} /><Err text={act.error} /><div><button className="btn pri" disabled={act.busy}>Show</button></div></form></Modal>}
      {open === 'import' && <Modal title="Import .env" onClose={() => setOpen('')}><Field label="Paste the file" hint="Existing names are replaced. Nothing is saved until you check the list and press Save."><textarea className="inp" rows={12} spellCheck={false} autoFocus value={text} onChange={(e) => setText(e.target.value)} /></Field><div><button className="btn pri" disabled={!text.trim()} onClick={bring}>Read it</button></div></Modal>}
      {open === 'history' && <Modal title="Earlier versions of .env" onClose={() => setOpen('')}><span className="mu">Kept on the server before each change made here. Who changed which names is on the <Link href="/activity">Activity</Link> page.</span><Err text={act.error} />{data.saves.map((n) => <div key={n} className="row between"><span>As it was until {at(n)}</span><button className="btn sm" disabled={watching || act.busy} onClick={() => act.run(async () => { await send({ undo: n }); setOpen('') })}>Put back</button></div>)}</Modal>}
    </Panel>
  )
}

function ComposeFile({ base, watching }: { base: string; watching: boolean }) {
  const { watch } = useShell()
  const { data, error, reload } = useData<{ path: string; text: string; sum: string }>(`${base}/file`, ['job'])
  const [text, setText] = useState<string | null>(null)
  const [code, setCode] = useState('')
  const act = useAction()
  if (!data) return <Panel title="Compose file"><Loading error={error} retry={reload} /></Panel>
  return (
    <Panel title="Compose file" side={text === null ? <button className="btn sm" disabled={watching} onClick={() => setText(data.text)}>Edit</button> : undefined}>
      <p className="pad mono mu wrap" style={{ paddingBottom: 0 }}>{data.path}</p>
      <form className="pad col" onSubmit={(e) => { e.preventDefault(); act.run(async () => { const j = await api<Job>('PUT', `${base}/file`, { text, ifSum: data.sum, code }); setText(null); setCode(''); watch(j.id) }) }}>
        {text === null ? <pre className="mono pre wrap" style={{ margin: 0 }}>{data.text}</pre> : <>
          <textarea className="inp" rows={24} spellCheck={false} aria-label="Compose file" value={text} onChange={(e) => setText(e.target.value)} style={{ whiteSpace: 'pre', overflow: 'auto' }} />
          <div className="note wa">A compose file can give a container the whole server, so saving takes a 2FA code. What changed restarts right away; if it doesn't come up, the old file comes back. If your deploys copy this file from Git, change it there too, or the next one undoes this.</div>
          <Code2FA value={code} set={setCode} /><Err text={act.error} />
          <div className="row"><button className="btn pri" disabled={act.busy || text === data.text}>Save and restart what changed</button><button type="button" className="btn" onClick={() => setText(null)}>Cancel</button></div>
        </>}
      </form>
    </Panel>
  )
}

function NewDocker({ s, base, onClose }: { s: Server; base: string; onClose: () => void }) {
  const { data: products } = useData<Product[]>('/products')
  const [f, set] = useState({ name: '', compose: '', env: '', environment: '', productId: 0, code: '' })
  const act = useAction()
  const up = (p: Partial<typeof f>) => set({ ...f, ...p })
  return (
    <Modal title={`New Docker app on ${s.name}`} onClose={onClose} wide>
      <form className="col" onSubmit={(e) => { e.preventDefault(); act.run(async () => { await post(base, f); onClose(); go(`${base}/${f.name}/settings`) }) }}>
        <div className="fields">
          <Field label="Name"><input className="inp mono" required autoFocus maxLength={60} spellCheck={false} value={f.name} onChange={(e) => up({ name: e.target.value })} placeholder="shop" /></Field>
          <Field label="Product"><select className="inp" value={f.productId} onChange={(e) => up({ productId: +e.target.value })}><option value={0}>None</option>{products?.map((p) => <option key={p.id} value={p.id}>{p.name}</option>)}</select></Field>
          <Field label="Environment"><select className="inp" required value={f.environment} onChange={(e) => up({ environment: e.target.value })}><option value="">Pick one</option><option value="production">Production</option><option value="staging">Staging</option></select></Field>
        </div>
        <Field label="compose.yml" hint="Every service needs an image from a registry; nothing is built on the server. Write image: ghcr.io/team/shop:${APP_TAG} to choose the version at each deploy. Publish ports as 127.0.0.1:4000:4000, because Docker opens others to everyone past the firewall."><textarea className="inp" rows={12} required spellCheck={false} style={{ whiteSpace: 'pre', overflow: 'auto' }} value={f.compose} onChange={(e) => up({ compose: e.target.value })} /></Field>
        <Field label=".env" hint="Optional. It is kept on the server only, readable by root."><textarea className="inp" rows={5} spellCheck={false} value={f.env} onChange={(e) => up({ env: e.target.value })} /></Field>
        <span className="mu sm">A compose file can give a container the whole server. Use only ones you trust.</span>
        <Code2FA value={f.code} set={(code) => up({ code })} />
        <Err text={act.error} /><div><button className="btn pri" disabled={act.busy}>Check and add</button></div>
      </form>
    </Modal>
  )
}

function Login({ base, name, onClose }: { base: string; name: string; onClose: () => void }) {
  const { toast } = useShell()
  const [f, set] = useState({ registry: 'ghcr.io', user: '', password: '' })
  const act = useAction()
  return (
    <Modal title="Log in to an image registry" onClose={onClose}>
      <form className="col" onSubmit={(e) => { e.preventDefault(); act.run(async () => { await post(`${base}-login`, f); toast('It works. The login is saved on the server.'); onClose() }) }}>
        <span className="mu">Only for private images. Docker checks the login and keeps it on {name}, in a file only root can read, but not encrypted. The panel doesn't store it.</span>
        <Field label="Registry"><input className="inp mono" required spellCheck={false} value={f.registry} onChange={(e) => set({ ...f, registry: e.target.value })} /></Field>
        <Field label="User name"><input className="inp mono" required autoComplete="off" spellCheck={false} value={f.user} onChange={(e) => set({ ...f, user: e.target.value })} /></Field>
        <Field label="Token" hint="Use one that can only read packages."><input className="inp mono" type="password" required autoComplete="off" value={f.password} onChange={(e) => set({ ...f, password: e.target.value })} /></Field>
        <Err text={act.error} /><div><button className="btn pri" disabled={act.busy}>Test and save</button></div>
      </form>
    </Modal>
  )
}

/** Docker apps with saved settings, for the Apps and product pages. */
export function DockerApps({ product, env }: { product?: number; env?: Env }) {
  const { data } = useData<DockerApp[]>('/docker', ['job'])
  const l = data?.filter((a) => (!product || a.productId === product) && (!env || a.environment === env))
  if (!l?.length) return null
  return <Panel title="Docker apps">{l.map((a) => <div className="line" key={a.id}><span className="grow"><Link href={`/servers/${a.serverId}/docker/${a.project}`}><b>{a.project}</b></Link><div className="mu sm">{!product && a.product && `${a.product} · `}{a.environment}</div></span><Link href={`/servers/${a.serverId}/docker`}>{a.server}</Link></div>)}</Panel>
}
