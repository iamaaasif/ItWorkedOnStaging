import { useState } from 'react'
import { ago, api, bytes, go, post, useData, type App, type AppDatabase, type AppStatus, type DO, type Env, type Job, type Kind, type Product, type Release, type Server, type Spec, type Zones } from '../api'
import { Copy, Err, Field, Icon, Link, LiveLog, Loading, Modal, Panel, Tags, Tone, useAction, useFilter, useShell } from '../ui'
import { readPM2, type PM2App } from '../pm2'
import { BackupsPage } from './Backups'
import { Browser } from './Browse'
import { DockerApps } from './Docker'
import { DomainList, ServerSelect } from './Domains'
import { EnvEditor } from './EnvEditor'
import { Files } from './Files'

const isNode = (s: Spec) => !s.kind || s.kind === 'node'
/** WordPress and folders without Git are edited in place, so they have no releases. */
const direct = (s: Spec) => !isNode(s) && !s.repo
export const kindWord = (s: Spec) => (s.kind === 'wordpress' ? `WordPress, PHP ${s.php}` : s.kind === 'php' ? `PHP ${s.php}` : s.kind === 'static' ? 'Static site' : `Node ${s.node}`)

function appTone(a: App): ['ok' | 'wa' | 'er' | 'run' | '', string] {
  if (direct(a.spec) && a.setupError) return ['er', 'Setup failed']
  if (direct(a.spec)) return a.deployKey ? ['ok', 'Set up'] : ['', 'Not set up yet']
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
            <td><Link href={`/apps/${a.id}`}><b>{a.name}</b></Link><div className="mono mu">{kindWord(a.spec)} · {a.environment}</div>{a.tags.length > 0 && <div className="row" style={{ gap: 4, marginTop: 3 }}>{a.tags.map((t) => <span key={t} className="chip">{t}</span>)}</div>}</td>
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
  const f = useFilter((data ?? []).filter((a) => !a.deleted), (a) => `${a.product} ${a.server} ${a.environment}`)
  if (!data) return <Loading error={error} retry={reload} />
  const live = data.filter((a) => !a.deleted), bin = data.filter((a) => a.deleted)
  return (
    <>
      <div className="row between"><h1>Apps</h1><Link className="btn pri" href="/apps/new"><Icon name="plus" size={14} />App</Link></div>
      {f.bar}
      <section className="pn">{live.length ? f.shown.length ? <AppTable apps={f.shown} /> : <div className="empty">Nothing matches.</div> : <div className="empty">No apps on your servers yet.</div>}</section>
      <DockerApps />
      {bin.length > 0 && <Panel title="Trash" side={<span className="mu sm">Kept for 7 days</span>}>{bin.map((a) => (
        <div className="line" key={a.id} style={{ alignItems: 'center' }}><span className="grow"><b>{a.name}</b> <span className="mu sm">deleted {ago(a.deleted)} from {a.server}</span></span>
          <button className="btn sm" onClick={() => attempt(async () => watch((await post<Job>(`/apps/${a.id}/restore`)).id))}>Restore</button></div>
      ))}</Panel>}
    </>
  )
}

const blank: Record<Kind, Spec> = {
  node: { name: '', kind: 'node', node: '24', repo: '', branch: 'main', install: 'npm ci', build: 'npm run build', start: 'npm start', port: 0, healthPath: '/', healthSecs: 30, memoryMB: 512 },
  wordpress: { name: '', kind: 'wordpress', php: '8.4', node: '', repo: '', branch: '', install: '', build: '', start: '', port: 0, healthPath: '', healthSecs: 30, memoryMB: 512 },
  php: { name: '', kind: 'php', php: '8.4', public: 'public', node: '', repo: '', branch: 'main', install: 'composer install --no-dev --optimize-autoloader', build: '', start: '', port: 0, healthPath: '', healthSecs: 30, memoryMB: 512 },
  static: { name: '', kind: 'static', public: 'dist', node: '24', repo: '', branch: 'main', install: 'npm ci', build: 'npm run build', start: '', port: 0, healthPath: '', healthSecs: 30, memoryMB: 512 },
}

function SpecFields({ s, set, fixed }: { s: Spec; set: (s: Spec) => void; fixed?: boolean }) {
  const text = (k: 'repo' | 'branch' | 'install' | 'build' | 'start' | 'healthPath' | 'public', more = {}) => <input className="inp mono" spellCheck={false} value={s[k] ?? ''} onChange={(e) => set({ ...s, [k]: e.target.value })} {...more} />
  const num = (k: 'healthSecs' | 'memoryMB', min: number, max: number) => <input className="inp" type="number" min={min} max={max} required value={s[k]} onChange={(e) => set({ ...s, [k]: +e.target.value })} />
  const node = isNode(s), git = node || !!s.repo || !fixed && s.branch !== ''
  const php = s.kind === 'php' || s.kind === 'wordpress'
  const cron = s.cron ?? []
  return (
    <>
      {!node && s.kind !== 'wordpress' && !fixed && <Field label="Files come from"><select className="inp" value={git ? 'git' : 'panel'} onChange={(e) => set(e.target.value === 'git' ? { ...blank[s.kind!], name: s.name, php: s.php } : { ...s, repo: '', branch: '', install: '', build: '', node: '', public: '' })}><option value="git">A Git repository</option><option value="panel">Files I upload here</option></select></Field>}
      {git && s.kind !== 'wordpress' && <Field label="Git repository" hint="https:// for public repos, or the SSH address for private ones. You get a deploy key to add there.">{text('repo', { required: true, placeholder: 'git@bitbucket.org:team/app.git' })}</Field>}
      <div className="fields">
        {git && s.kind !== 'wordpress' && <Field label="Branch">{text('branch', { required: true })}</Field>}
        {php && <Field label="PHP version"><select className="inp" value={s.php} onChange={(e) => set({ ...s, php: e.target.value })}>{['8.5', '8.4', '8.3', '8.2', '8.1'].map((v) => <option key={v}>{v}</option>)}</select></Field>}
        {(node || git && s.kind !== 'wordpress') && <Field label="Node version" hint={node ? undefined : 'For building. Pick none if npm isn\'t used.'}><select className="inp" value={s.node} onChange={(e) => set({ ...s, node: e.target.value })}>{!node && <option value="">None</option>}{[...new Set(['26', '24', '22', '20', '18', s.node])].filter(Boolean).map((v) => <option key={v}>{v}</option>)}</select></Field>}
        {git && !node && s.kind !== 'wordpress' && <Field label="Web folder" hint="Inside the repository. Empty means all of it.">{text('public', { placeholder: 'public' })}</Field>}
        {node && <Field label="Memory limit, MB" hint="Restarted if it goes over.">{num('memoryMB', 64, 262144)}</Field>}
      </div>
      {git && s.kind !== 'wordpress' && <div className="fields">
        <Field label="Install command">{text('install')}</Field>
        <Field label="Build command" hint="Leave empty if there is nothing to build.">{text('build')}</Field>
        {node && <Field label="Start command" hint="The app must listen on the PORT env var.">{text('start', { required: true })}</Field>}
      </div>}
      {node && <div className="fields">
        <Field label="Health check path" hint="A release goes live only after this answers. Empty checks that the port opens.">{text('healthPath', { placeholder: '/health' })}</Field>
        <Field label="Wait for it, seconds">{num('healthSecs', 1, 300)}</Field>
      </div>}
      {fixed && <div className="col tight"><b className="sm">Scheduled commands</b>
        {cron.map((c, i) => <div className="row" key={i} style={{ flexWrap: 'nowrap' }}><input className="inp mono" style={{ width: 140 }} aria-label="Schedule" placeholder="*/5 * * * *" required value={c.when} onChange={(e) => set({ ...s, cron: cron.map((x, j) => (j === i ? { ...x, when: e.target.value } : x)) })} /><input className="inp mono" aria-label="Command" required placeholder={php ? 'php artisan schedule:run' : 'npm run report'} value={c.command} onChange={(e) => set({ ...s, cron: cron.map((x, j) => (j === i ? { ...x, command: e.target.value } : x)) })} /><button type="button" className="btn sm" onClick={() => set({ ...s, cron: cron.filter((_, j) => j !== i) })}>Remove</button></div>)}
        <div><button type="button" className="btn sm" onClick={() => set({ ...s, cron: [...cron, { when: '', command: '' }] })}>Add a command</button> <span className="mu sm">Runs in the app's folder with its env vars. Five cron fields, in the server's time zone.</span></div>
      </div>}
    </>
  )
}

const KINDS: [Kind, string, string][] = [['node', 'Node.js', 'From Git, with zero-downtime deploys'], ['wordpress', 'WordPress', 'Installed for you, with a database'], ['php', 'PHP', 'Laravel or plain PHP'], ['static', 'Static site', 'HTML, or built from Git']]

/** Databases an app on this kind can use. */
function DatabaseSelect({ value, set, clusters, mysql, need }: { value: string; set: (v: string) => void; clusters: DO | null; mysql: boolean; need: boolean }) {
  const list = clusters?.databases?.filter((d) => d.engine === 'mysql' || !mysql && d.engine === 'pg') ?? []
  return (
    <Field label="Database" hint="Its address and login go into the app's env vars."><select className="inp" value={value} onChange={(e) => set(e.target.value)}>
      {!need && <option value="">None</option>}<option value="local">MariaDB on the server</option>{list.map((d) => <option key={d.id} value={d.id}>{d.name} (DigitalOcean {d.engine === 'pg' ? 'PostgreSQL' : 'MySQL'})</option>)}
    </select></Field>
  )
}

export function NewApp() {
  const q = new URLSearchParams(location.search)
  const { data: products, error } = useData<Product[]>('/products')
  const { data: servers } = useData<Server[]>('/servers', ['server'])
  const { data: dos } = useData<DO>('/do')
  const { data: cf } = useData<Zones>('/cloudflare')
  const [f, set] = useState({ name: '', product: q.get('product') ?? '', server: q.get('server') ?? '', environment: (q.get('env') ?? 'production') as Env, database: '', host: '', title: '', user: '', email: '', password: '' })
  const [spec, setSpec] = useState(blank.node)
  const [pm2, setPM2] = useState<PM2App | null>(null)
  const [importing, setImporting] = useState(false)
  const act = useAction()
  const { watch, attempt } = useShell()
  if (!products || !servers) return <Loading error={error} />
  const usable = servers.some((s) => s.enrolled && !s.destroyed && s.hello.mode !== 'watch')
  if (!products.length || !usable)
    return <><h1>New app</h1><section className="pn empty"><span>An app needs a server the panel may change, and a product to belong to.</span><div className="row">{!usable && <Link className="btn pri" href="/servers/new">Attach a server</Link>}{!products.length && <Link className="btn pri" href="/products/new">Add a product</Link>}</div></section></>
  const wp = spec.kind === 'wordpress'
  const manual = !!cf && !cf.connected
  const vars = pm2 ? (f.environment === 'staging' ? pm2.staging : pm2.env) : {}
  const pick = (kind: Kind) => { setPM2(null); setSpec(blank[kind]); set({ ...f, database: kind === 'wordpress' ? 'local' : '' }) }
  return (
    <>
      <div className="col tight"><Link href="/apps" className="sm">← Apps</Link><h1>New app</h1></div>
      <form className="pn pad col" style={{ maxWidth: 860 }} onSubmit={(e) => {
        e.preventDefault()
        act.run(async () => {
          const r = await post<{ id: number; job: Job }>('/apps', {
            name: f.name, productId: +f.product, serverId: f.server, environment: f.environment, spec, database: f.database,
            domain: f.host ? { host: f.host, kind: 'app', dns: manual ? 'manual' : 'auto', noIndex: f.environment === 'staging' } : undefined,
            wordpress: wp ? { title: f.title, user: f.user, email: f.email, password: f.password } : undefined,
          })
          if (Object.keys(vars).length) {
            const secret = /KEY|SECRET|TOKEN|PASS|PWD|DSN|_URL$|CREDENTIAL/i
            await attempt(() => api('PUT', '/env', { product: +f.product, app: r.id, env: f.environment, apply: false, set: Object.entries(vars).map(([key, value]) => ({ key, value, secret: secret.test(key) })), unset: [] }), `${Object.keys(vars).length} env vars imported.`)
          }
          go(`/apps/${r.id}`); watch(r.job.id)
        })
      }}>
        <div className="cards kinds" role="radiogroup" aria-label="Kind of app">{KINDS.map(([k, name, about]) => <label key={k} className={`pn card kind ${spec.kind === k ? 'on' : ''}`}><input type="radio" name="kind" className="sr" checked={spec.kind === k} onChange={() => pick(k)} /><b>{name}</b><span className="mu sm">{about}</span></label>)}</div>
        <div className="fields pairs">
          <Field label="Name" hint="Lower-case letters, digits and dashes. It can't be changed later."><input className="inp mono" required autoFocus value={f.name} onChange={(e) => set({ ...f, name: e.target.value.toLowerCase().replace(/[^a-z0-9-]/g, '-') })} placeholder="dakly-api" maxLength={28} /></Field>
          <Field label="Product"><select className="inp" required value={f.product} onChange={(e) => set({ ...f, product: e.target.value })}><option value="">Pick one</option>{products.map((p) => <option key={p.id} value={p.id}>{p.name}</option>)}</select></Field>
          <Field label="Environment"><select className="inp" value={f.environment} onChange={(e) => set({ ...f, environment: e.target.value as Env })}><option value="production">Production</option><option value="staging">Staging</option></select></Field>
          <ServerSelect servers={servers} value={f.server} set={(server) => set({ ...f, server })} />
        </div>
        {isNode(spec) && <div className="row"><button type="button" className="btn sm" onClick={() => setImporting(true)}>Import from a PM2 file</button>{pm2 && <span className="mu sm">Filled in from {pm2.name}, with {Object.keys(vars).length} env vars to be saved</span>}</div>}
        {!!pm2?.notes.length && <div className="note wa col tight">{pm2.notes.map((n) => <span key={n}>{n}</span>)}</div>}
        <SpecFields s={spec} set={setSpec} />
        <div className="fields">
          <Field label="Domain" hint={manual ? "Cloudflare isn't connected, so you set the DNS record yourself and the site has no HTTPS." : wp ? 'Must be in Cloudflare. It gets a DNS record and a certificate.' : 'Optional. It gets a DNS record and a certificate.'}><input className="inp mono" required={wp} value={f.host} onChange={(e) => set({ ...f, host: e.target.value })} placeholder="app.example.com" /></Field>
          {spec.kind !== 'static' && <DatabaseSelect value={f.database} set={(database) => set({ ...f, database })} clusters={dos} mysql={wp} need={wp} />}
        </div>
        {wp && <><div className="fields pairs">
          <Field label="Site title"><input className="inp" required value={f.title} onChange={(e) => set({ ...f, title: e.target.value })} /></Field>
          <Field label="WordPress user"><input className="inp" required autoComplete="off" value={f.user} onChange={(e) => set({ ...f, user: e.target.value })} /></Field>
          <Field label="Email"><input className="inp" type="email" required value={f.email} onChange={(e) => set({ ...f, email: e.target.value })} /></Field>
          <Field label="Password" hint="At least 12 characters."><input className="inp" type="password" autoComplete="new-password" minLength={12} required value={f.password} onChange={(e) => set({ ...f, password: e.target.value })} /></Field>
        </div></>}
        <Err text={act.error} />
        <div><button className="btn pri" disabled={act.busy}>Create app</button></div>
      </form>
      {importing && <PM2Import onClose={() => setImporting(false)} onPick={(a) => { setPM2(a); setSpec({ ...spec, start: a.start, memoryMB: a.memoryMB }); set({ ...f, name: a.name || f.name }); setImporting(false) }} />}
    </>
  )
}

function PM2Import({ onClose, onPick }: { onClose: () => void; onPick: (a: PM2App) => void }) {
  const [text, setText] = useState('')
  const [apps, setApps] = useState<PM2App[] | null>(null)
  const act = useAction()
  const read = (t: string) => act.run(async () => { const l = readPM2(t); if (l.length === 1) onPick(l[0]); else setApps(l) })
  return (
    <Modal title="Import from a PM2 file" onClose={onClose} wide>
      {apps ? <><span className="mu">There are {apps.length} apps in it. Pick the one to add now.</span>{apps.map((a, i) => <div key={i} className="row between"><span className="grow wrap"><b>{a.name}</b><div className="mono mu">{a.start}</div></span><button className="btn sm" onClick={() => onPick(a)}>Use this one</button></div>)}</> : <form className="col" onSubmit={(e) => { e.preventDefault(); read(text) }}>
        <Field label="Contents of ecosystem.config.js" hint="It is only read in this browser, never run. Values that are worked out by code are left out, and you'll see which."><textarea className="inp" rows={14} required autoFocus spellCheck={false} value={text} onChange={(e) => setText(e.target.value)} placeholder={"module.exports = {\n  apps: [{ name: 'api', script: 'dist/server.js', env: { NODE_ENV: 'production' } }]\n}"} /></Field>
        <Field label="Or choose the file"><input className="inp" type="file" accept=".js,.cjs,.mjs,.json" onChange={(e) => e.target.files?.[0]?.text().then(setText)} /></Field>
        <Err text={act.error} /><div><button className="btn pri" disabled={!text.trim()}>Read it</button></div>
      </form>}
    </Modal>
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
  const node = isNode(a.spec), flat = direct(a.spec)
  const tabs = [['', flat ? 'Overview' : 'Deploys'], ['domains', 'Domains'], ['env', 'Env vars'], ['files', 'Files'], ...(a.spec.kind === 'static' ? [] : [['data', 'Database']]), ['backups', 'Backups'], ['logs', 'Live logs'], ['settings', 'Settings']]
  const state: Record<string, ['ok' | 'wa' | 'er' | '', string]> = { running: ['ok', 'Running'], failed: ['er', 'Crashing'], stopped: ['wa', 'Stopped'], new: ['', flat ? 'Not set up yet' : 'Not deployed yet'] }
  const [tone, word] = st ? state[st.state] ?? ['', st.state] : ['wa', 'State unknown'] as const
  return (
    <>
      <div className="row between">
        <div className="col tight">
          <Link href={`/products/${a.productId}`} className="sm">← {a.product}</Link>
          <div className="row"><h1>{a.name}</h1><span className="chip"><span className={`dot ${tone}`} />{word}</span><span className="chip">{a.environment}</span>{a.protected && <span className="chip"><Icon name="shield" size={12} />Protected</span>}<Tags kind="app" id={id} tags={a.tags} onSaved={reload} /></div>
          <div className="mono mu wrap"><Link href={`/servers/${a.serverId}`}>{a.server}</Link>{st?.port ? ` · 127.0.0.1:${st.port}` : ''} · {node && st?.node ? `Node ${st.node}` : kindWord(a.spec)}{st?.memory ? ` · ${bytes(st.memory)}${node ? ` of ${a.spec.memoryMB} MB` : ''}` : ''}{st?.restarts ? ` · ${st.restarts} crashes` : ''}</div>
        </div>
        <div className="row">
          <button className="btn" disabled={!a.live && !flat || deploying} onClick={() => job('restart')}>Restart</button>
          {!flat && <button className="btn pri" disabled={deploying || !a.deployKey} onClick={() => job('deploy')}><Icon name="play" size={14} />{deploying ? 'Deploying…' : `Deploy ${a.spec.branch}`}</button>}
        </div>
      </div>
      {data.statusError && <div className="note wa">{data.statusError}</div>}
      {!a.deployKey && !a.live && <div className="note wa row between"><span>The server hasn't prepared this app yet.</span><button className="btn sm" onClick={() => job('provision')}>Try again</button></div>}
      {direct(a.spec) && a.setupError && <div className="note er">The setup didn't finish: {a.setupError}. If the domain is what failed, try it again on the Domains page. Otherwise move this app to the trash and create it again under another name.</div>}
      {a.envPending && <div className="note wa row between"><span>Env var changes are saved but not running yet.</span><button className="btn sm" onClick={() => job('restart')}>Apply now</button></div>}
      <nav className="tabs" aria-label="App sections">{tabs.map(([k, l]) => <Link key={k} href={`/apps/${id}${k && '/' + k}`} className={tab === k ? 'on' : ''} aria-current={tab === k ? 'page' : undefined}>{l}</Link>)}</nav>
      {tab === '' && flat && <DomainList app={a} />}
      {tab === 'data' && <Database app={a} />}
      {tab === 'domains' && <DomainList app={a} />}
      {tab === 'backups' && <BackupsPage app={a} />}
      {tab === '' && !flat && <>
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
      {tab === 'logs' && <Panel title="App output">{a.live || flat ? <LiveLog url={`/api/apps/${id}/logs`} /> : <div className="empty">Deploy the app to see its output.</div>}</Panel>}
      {tab === 'env' && <EnvEditor title={`Env vars, ${a.environment}`} hint={node ? 'PORT and HOST are set by the panel.' : a.spec.kind === 'static' ? 'Used while building.' : a.spec.kind === 'wordpress' ? 'Defined as constants for WordPress.' : 'Written to the .env file next to the code, the way Laravel reads it.'} scope={{ product: a.productId, app: a.id, env: a.environment }} hasLive={!!a.live} />}
      {tab === 'files' && <Files app={a} />}
      {tab === 'settings' && <>
        <Settings app={a} onSaved={reload} />
        {!flat && a.deployKey && <DeployKey text={a.deployKey} />}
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

function Database({ app }: { app: App }) {
  const { destroy, attempt, watch } = useShell()
  const { data, error, reload } = useData<AppDatabase[]>(`/databases?app=${app.id}`, ['job'])
  const { data: dos } = useData<DO>('/do')
  const [pick, setPick] = useState('local')
  const { user } = useShell()
  return (<>
    <Panel title="Database">
      {!data ? <Loading error={error} retry={reload} /> : data.length ? data.map((d) => (
        <div className="line" key={d.id} style={{ alignItems: 'center' }}><span className="grow wrap"><b>{d.name}</b><div className="mu sm">{d.cluster ? `${d.engine === 'pg' ? 'PostgreSQL' : 'MySQL'} on the cluster ${d.clusterName}, with TLS` : 'MariaDB on the server'} · login in the env vars</div></span><button className="btn sm dan" onClick={() => destroy('database.remove', String(d.id), reload)}>Remove…</button></div>
      )) : app.spec.kind === 'static' ? <div className="empty">A static site has no database.</div> : <div className="pad row" style={{ alignItems: 'flex-end' }}><div style={{ width: 320, maxWidth: '100%' }}><DatabaseSelect value={pick} set={setPick} clusters={dos} mysql={false} need /></div><button className="btn" onClick={() => attempt(async () => watch((await post<Job>(`/apps/${app.id}/database`, { cluster: pick === 'local' ? '' : pick })).id))}>Add database</button></div>}
    </Panel>
    {(user.role === 'owner' || user.role === 'admin') && data?.map((d) => <Browser key={d.id} db={d} />)}
  </>
  )
}

function Settings({ app, onSaved }: { app: App; onSaved: () => void }) {
  const [s, set] = useState(app.spec)
  const act = useAction()
  const { toast, watch } = useShell()
  return (
    <Panel title="Build and run" side={<span className="mu sm">{isNode(app.spec) ? 'Takes effect at the next deploy' : 'Applied right away; builds at the next deploy'}</span>}>
      <form className="pad col" onSubmit={(e) => { e.preventDefault(); act.run(async () => { const j = await api<Job | null>('PUT', `/apps/${app.id}`, s); toast('Saved.'); onSaved(); if (j) watch(j.id) }) }}>
        <SpecFields s={s} set={set} fixed /><Err text={act.error} /><div><button className="btn pri" disabled={act.busy}>Save</button></div>
      </form>
    </Panel>
  )
}
