import { useState } from 'react'
import { ago, api, bytes, go, post, useData, type App, type AppStatus, type Env, type Job, type Product, type Release, type Server, type Spec } from '../api'
import { Copy, Err, Field, Icon, Link, LiveLog, Loading, Panel, Tone, useAction, useShell } from '../ui'
import { EnvEditor } from './EnvEditor'
import { Files } from './Files'

function appTone(a: App): ['ok' | 'wa' | 'er' | 'run' | '', string] {
  if (a.last?.status === 'running') return ['run', 'Deploying']
  if (a.last?.status === 'failed') return ['er', a.live ? `Deploy failed, ${a.live} still live` : 'Deploy failed']
  if (!a.live) return ['', 'Not deployed yet']
  if (a.envPending) return ['wa', 'Env changes waiting']
  return ['ok', `${a.live} live`]
}

export function AppTable({ apps, hideProduct }: { apps: App[]; hideProduct?: boolean }) {
  return (
    <div className="scroll"><table style={{ minWidth: 620 }}>
      <thead><tr><th>App</th>{!hideProduct && <th>Product</th>}<th>Server</th><th>State</th><th>Last deploy</th></tr></thead>
      <tbody>{apps.map((a) => {
        const [tone, word] = appTone(a)
        return (
          <tr key={a.id}>
            <td><Link href={`/apps/${a.id}`}><b>{a.name}</b></Link><div className="mono mu">Node {a.spec.node} · {a.environment}</div></td>
            {!hideProduct && <td><Link href={`/products/${a.productId}`}>{a.product}</Link></td>}
            <td><Link href={`/servers/${a.serverId}`}>{a.server}</Link></td>
            <td><Tone level={tone}>{word}</Tone></td>
            <td className="mu sm">{a.last ? `${ago(a.last.at)} by ${a.last.by}` : ''}</td>
          </tr>
        )
      })}</tbody>
    </table></div>
  )
}

export function Apps() {
  const { attempt, watch } = useShell()
  const { data, error, reload } = useData<App[]>('/apps', ['job'])
  if (!data) return <Loading error={error} retry={reload} />
  const live = data.filter((a) => !a.deleted), bin = data.filter((a) => a.deleted)
  return (
    <>
      <div className="row between"><h1>Apps</h1><Link className="btn pri" href="/apps/new"><Icon name="plus" size={14} />Node app</Link></div>
      <section className="pn">{live.length ? <AppTable apps={live} /> : <div className="empty">No apps on your servers yet.</div>}</section>
      {bin.length > 0 && <Panel title="Trash" side={<span className="mu sm">Kept for 7 days</span>}>{bin.map((a) => (
        <div className="line" key={a.id} style={{ alignItems: 'center' }}><span className="grow"><b>{a.name}</b> <span className="mu sm">deleted {ago(a.deleted)} from {a.server}</span></span>
          <button className="btn sm" onClick={() => attempt(async () => watch((await post<Job>(`/apps/${a.id}/restore`)).id))}>Restore</button></div>
      ))}</Panel>}
    </>
  )
}

const blank: Spec = { name: '', node: '24', repo: '', branch: 'main', install: 'npm ci', build: 'npm run build', start: 'npm start', port: 0, healthPath: '/', healthSecs: 30, memoryMB: 512 }

function SpecFields({ s, set }: { s: Spec; set: (s: Spec) => void }) {
  const text = (k: 'repo' | 'branch' | 'install' | 'build' | 'start' | 'healthPath', more = {}) => <input className="inp mono" spellCheck={false} value={s[k]} onChange={(e) => set({ ...s, [k]: e.target.value })} {...more} />
  const num = (k: 'healthSecs' | 'memoryMB', min: number, max: number) => <input className="inp" type="number" min={min} max={max} required value={s[k]} onChange={(e) => set({ ...s, [k]: +e.target.value })} />
  return (
    <>
      <Field label="Git repository" hint="https:// for public repos, or the SSH address for private ones. You get a deploy key to add there.">{text('repo', { required: true, placeholder: 'git@bitbucket.org:team/app.git' })}</Field>
      <div className="fields">
        <Field label="Branch">{text('branch', { required: true })}</Field>
        <Field label="Node version"><select className="inp" value={s.node} onChange={(e) => set({ ...s, node: e.target.value })}>{[...new Set(['26', '24', '22', '20', '18', s.node])].map((v) => <option key={v}>{v}</option>)}</select></Field>
        <Field label="Memory limit, MB" hint="Restarted if it goes over.">{num('memoryMB', 64, 262144)}</Field>
      </div>
      <div className="fields">
        <Field label="Install command">{text('install')}</Field>
        <Field label="Build command" hint="Leave empty if there is nothing to build.">{text('build')}</Field>
        <Field label="Start command" hint="The app must listen on the PORT env var.">{text('start', { required: true })}</Field>
      </div>
      <div className="fields">
        <Field label="Health check path" hint="A release goes live only after this answers. Empty checks that the port opens.">{text('healthPath', { placeholder: '/health' })}</Field>
        <Field label="Wait for it, seconds">{num('healthSecs', 1, 300)}</Field>
      </div>
    </>
  )
}

export function NewApp() {
  const q = new URLSearchParams(location.search)
  const { data: products, error } = useData<Product[]>('/products')
  const { data: servers } = useData<Server[]>('/servers', ['server'])
  const [f, set] = useState({ name: '', product: q.get('product') ?? '', server: q.get('server') ?? '', environment: (q.get('env') ?? 'production') as Env })
  const [spec, setSpec] = useState(blank)
  const act = useAction()
  const { toast } = useShell()
  if (!products || !servers) return <Loading error={error} />
  if (!products.length || !servers.some((s) => s.enrolled))
    return <><h1>New Node app</h1><section className="pn empty"><span>An app needs a server to run on and a product to belong to.</span><div className="row">{!servers.some((s) => s.enrolled) && <Link className="btn pri" href="/servers/new">Attach a server</Link>}{!products.length && <Link className="btn pri" href="/products/new">Add a product</Link>}</div></section></>
  return (
    <>
      <div className="col tight"><Link href="/apps" className="sm">← Apps</Link><h1>New Node app</h1></div>
      <form className="pn pad col" style={{ maxWidth: 860 }} onSubmit={(e) => {
        e.preventDefault()
        act.run(async () => {
          const r = await post<{ id: number; warning: string }>('/apps', { name: f.name, productId: +f.product, serverId: f.server, environment: f.environment, spec })
          if (r.warning) toast(r.warning, true)
          go(`/apps/${r.id}`)
        })
      }}>
        <div className="fields">
          <Field label="Name" hint="Lower-case letters, digits and dashes. It can't be changed later."><input className="inp mono" required autoFocus value={f.name} onChange={(e) => set({ ...f, name: e.target.value.toLowerCase().replace(/[^a-z0-9-]/g, '-') })} placeholder="dakly-api" maxLength={28} /></Field>
          <Field label="Product"><select className="inp" required value={f.product} onChange={(e) => set({ ...f, product: e.target.value })}><option value="">Pick one</option>{products.map((p) => <option key={p.id} value={p.id}>{p.name}</option>)}</select></Field>
          <Field label="Environment"><select className="inp" value={f.environment} onChange={(e) => set({ ...f, environment: e.target.value as Env })}><option value="production">Production</option><option value="staging">Staging</option></select></Field>
          <Field label="Server"><select className="inp" required value={f.server} onChange={(e) => set({ ...f, server: e.target.value })}><option value="">Pick one</option>{servers.filter((s) => s.enrolled).map((s) => <option key={s.id} value={s.id} disabled={!s.online}>{s.name}{s.online ? '' : ' (offline)'}</option>)}</select></Field>
        </div>
        <SpecFields s={spec} set={setSpec} />
        <Err text={act.error} />
        <div><button className="btn pri" disabled={act.busy}>{act.busy ? 'Preparing the server…' : 'Create app'}</button></div>
      </form>
    </>
  )
}

export function AppPage({ id, tab }: { id: number; tab: string }) {
  const { attempt, watch, destroy } = useShell()
  const { data, error, reload } = useData<{ app: App; releases: Release[]; status: AppStatus | null; statusError: string }>(`/apps/${id}`, ['job', 'server'])
  if (!data) return <Loading error={error} retry={reload} />
  const a = data.app, st = data.status
  if (a.deleted) return <><h1>{a.name}</h1><div className="note wa">This app is in the trash. Restore it from <Link href="/apps">Apps</Link>.</div></>
  const job = (path: string, body = {}) => attempt(async () => watch((await post<Job>(`/apps/${id}/${path}`, body)).id))
  const deploying = a.last?.status === 'running'
  const tabs = [['', 'Deploys'], ['logs', 'Live logs'], ['env', 'Env vars'], ['files', 'Files'], ['settings', 'Settings']]
  const state: Record<string, ['ok' | 'wa' | 'er' | '', string]> = { running: ['ok', 'Running'], failed: ['er', 'Crashing'], stopped: ['wa', 'Stopped'], new: ['', 'Not deployed yet'] }
  const [tone, word] = st ? state[st.state] ?? ['', st.state] : ['wa', 'State unknown'] as const
  return (
    <>
      <div className="row between">
        <div className="col tight">
          <Link href={`/products/${a.productId}`} className="sm">← {a.product}</Link>
          <div className="row"><h1>{a.name}</h1><span className="chip"><span className={`dot ${tone}`} />{word}</span><span className="chip">{a.environment}</span>{a.protected && <span className="chip"><Icon name="shield" size={12} />Protected</span>}</div>
          <div className="mono mu wrap"><Link href={`/servers/${a.serverId}`}>{a.server}</Link>{st?.port ? ` · 127.0.0.1:${st.port}` : ''} · Node {st?.node || a.spec.node}{st?.memory ? ` · ${bytes(st.memory)} of ${a.spec.memoryMB} MB` : ''}{st?.restarts ? ` · ${st.restarts} crashes` : ''}</div>
        </div>
        <div className="row">
          <button className="btn" disabled={!a.live || deploying} onClick={() => job('restart')}>Restart</button>
          <button className="btn pri" disabled={deploying || !a.deployKey} onClick={() => job('deploy')}><Icon name="play" size={14} />{deploying ? 'Deploying…' : `Deploy ${a.spec.branch}`}</button>
        </div>
      </div>
      {data.statusError && <div className="note wa">{data.statusError}</div>}
      {!a.deployKey && <div className="note wa row between"><span>The server hasn't prepared this app yet.</span><button className="btn sm" onClick={() => attempt(() => post(`/apps/${id}/provision`), 'Ready.').then(reload)}>Try again</button></div>}
      {a.envPending && <div className="note wa row between"><span>Env var changes are saved but not running yet.</span><button className="btn sm" onClick={() => job('restart')}>Apply now</button></div>}
      <nav className="tabs" aria-label="App sections">{tabs.map(([k, l]) => <Link key={k} href={`/apps/${id}${k && '/' + k}`} className={tab === k ? 'on' : ''} aria-current={tab === k ? 'page' : undefined}>{l}</Link>)}</nav>
      {tab === '' && <>
        {!a.live && a.deployKey && a.spec.repo.includes('@') && <DeployKey text={a.deployKey} />}
        <Panel title="Releases" side={<span className="mu sm">The last five stay on the server for rollback</span>}>
          {!data.releases.length ? <div className="empty">Nothing deployed yet.</div> : (
            <div className="scroll"><table style={{ minWidth: 640 }}><thead><tr><th>Release</th><th>Commit</th><th>By</th><th>Result</th><th /></tr></thead><tbody>
              {data.releases.map((r) => (
                <tr key={r.number}>
                  <td className="mono"><button className="link" onClick={() => watch(r.jobId)}>{r.name}</button> {r.name === a.live && <span className="chip ok">live</span>}</td>
                  <td className="wrap">{r.commit && <span className="mono mu">{r.commit.slice(0, 7)} </span>}{r.subject}</td>
                  <td>{r.by}<div className="mu sm">{ago(r.at)}</div></td>
                  <td>{r.status === 'running' ? <Tone level="run">Running</Tone> : r.status === 'ok' ? <Tone level="ok">{Math.max(1, Math.round(r.ms / 1000))} s</Tone> : <Tone level="er"><span className="wrap sm">{r.error || 'Failed'}</span></Tone>}</td>
                  <td className="end">{r.name !== a.live && r.status === 'ok' && st?.releases.includes(r.name) && <button className="btn sm" onClick={() => job('rollback', { release: r.name })}>Roll back</button>}</td>
                </tr>
              ))}
            </tbody></table></div>
          )}
        </Panel>
      </>}
      {tab === 'logs' && <Panel title="App output">{a.live ? <LiveLog url={`/api/apps/${id}/logs`} /> : <div className="empty">Deploy the app to see its output.</div>}</Panel>}
      {tab === 'env' && <EnvEditor title={`Env vars, ${a.environment}`} hint="PORT and HOST are set by the panel." scope={{ product: a.productId, app: a.id, env: a.environment }} hasLive={!!a.live} />}
      {tab === 'files' && <Files app={a} />}
      {tab === 'settings' && <>
        <Settings app={a} onSaved={reload} />
        {a.deployKey && <DeployKey text={a.deployKey} />}
        <Panel title="Danger zone"><div className="pad row between">
          <span className="grow mu" style={{ minWidth: 220 }}>{a.protected ? "Protected apps can't be deleted until the protection is removed." : 'A deleted app stops at once and stays in the trash for 7 days.'}</span>
          {a.protected ? <button className="btn" onClick={() => destroy('app.unprotect', String(id), reload)}>Remove protection…</button>
            : <><button className="btn" onClick={() => attempt(() => post(`/apps/${id}/protect`), 'Protected.').then(reload)}>Protect</button><button className="btn dan" onClick={() => destroy('app.delete', String(id), () => go('/apps'))}>Delete app…</button></>}
        </div></Panel>
      </>}
    </>
  )
}

function DeployKey({ text }: { text: string }) {
  return <Panel title="Deploy key"><div className="pad col"><span className="mu">For a private repo, add this to it as a read-only access key (GitHub: Deploy keys, Bitbucket: Access keys). The private half never leaves the server.</span><Copy text={text} /></div></Panel>
}

function Settings({ app, onSaved }: { app: App; onSaved: () => void }) {
  const [s, set] = useState(app.spec)
  const act = useAction()
  const { toast } = useShell()
  return (
    <Panel title="Build and run" side={<span className="mu sm">Takes effect at the next deploy</span>}>
      <form className="pad col" onSubmit={(e) => { e.preventDefault(); act.run(async () => { await api('PUT', `/apps/${app.id}`, s); toast('Saved.'); onSaved() }) }}>
        <SpecFields s={s} set={set} /><Err text={act.error} /><div><button className="btn pri" disabled={act.busy}>Save</button></div>
      </form>
    </Panel>
  )
}
