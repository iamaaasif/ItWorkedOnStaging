import { useState } from 'react'
import { api, post, useData, type App, type Domain, type Job, type Server, type Zone, type Zones } from '../api'
import { Check, Err, Field, Icon, Link, Loading, Modal, Panel, Tone, useAction, useShell } from '../ui'

const tone = { active: 'ok', pending: 'run', conflict: 'wa', failed: 'er' } as const
const word = { active: 'Working', pending: 'Setting up', conflict: 'Record in the way', failed: 'Failed' }

export function DomainsPage() {
  const { user } = useShell()
  return <><h1>Domains</h1><DomainList />{!user.limited && <ZoneList />}</>
}

/** Every domain, or those of one app. */
export function DomainList({ app }: { app?: App }) {
  const { attempt, watch, destroy } = useShell()
  const { data, error, reload } = useData<{ domains: Domain[]; platform: { host: string; app: string; appId: string }[] }>('/domains', ['domain', 'job'])
  const [form, setForm] = useState<Domain | 'new' | null>(null)
  if (!data) return <Loading error={error} retry={reload} />
  const list = data.domains.filter((d) => !app || d.appId === app.id)
  const run = (path: string) => attempt(async () => watch((await post<Job>(path)).id))
  return (
    <>
      <Panel title={app ? 'Domains of this app' : 'On your servers'} side={<button className="btn sm" onClick={() => setForm('new')}><Icon name="plus" size={13} />Domain</button>}>
        {!list.length ? <div className="empty">{app ? 'This app has no domain yet. Add one and it gets its DNS record and certificate by itself.' : 'No domains yet.'}</div> : (
          <div className="scroll"><table style={{ minWidth: 720 }}><thead><tr><th>Domain</th>{!app && <th>Goes to</th>}<th>State</th><th>Certificate</th><th /></tr></thead><tbody>
            {list.map((d) => (
              <tr key={d.id}>
                <td><a href={`https://${d.host.replace('*.', 'www.')}`} target="_blank" rel="noreferrer"><b className="wrap">{d.host}</b></a>
                  <div className="row" style={{ gap: 4 }}>{d.proxied && <span className="chip">Cloudflare proxy</span>}{d.dns === 'manual' && <span className="chip">DNS by hand</span>}{d.authUser && <span className="chip"><Icon name="lock" size={11} />Password</span>}{d.noIndex && <span className="chip">Hidden from search</span>}</div></td>
                {!app && <td>{d.kind === 'app' ? <Link href={`/apps/${d.appId}`}>{d.app}</Link> : d.kind === 'port' ? <span className="mono">port {d.port}</span> : <span className="mono wrap">{d.redirect}</span>}<div className="mu sm">{d.server}</div></td>}
                <td style={{ maxWidth: 320 }}><Tone level={tone[d.status]}>{word[d.status]}</Tone>{d.error && <div className="mu sm wrap">{d.error}</div>}</td>
                <td className="sm">{d.until ? `Until ${new Date(d.until * 1000).toLocaleDateString()}` : <span className="mu">None yet</span>}{d.certError && <div className="c-wa wrap">{d.certError}</div>}</td>
                <td className="end"><span className="row" style={{ justifyContent: 'flex-end' }}>
                  {app?.spec.kind === 'wordpress' && d.status === 'active' && <button className="btn sm" title="Makes this the address WordPress uses, and rewrites links" onClick={() => attempt(async () => watch((await post<Job>(`/apps/${app.id}/url`, { host: d.host })).id))}>Make main address</button>}
                  {d.status === 'conflict' ? <button className="btn sm dan" onClick={() => destroy('domain.takeover', String(d.id), reload)}>Replace the record…</button>
                    : d.status !== 'active' && <button className="btn sm" onClick={() => run(`/domains/${d.id}/retry`)}>Try again</button>}
                  <button className="btn sm" onClick={() => setForm(d)}>Edit</button>
                  <button className="btn sm dan" onClick={() => destroy('domain.remove', String(d.id), reload)}>Delete…</button>
                </span></td>
              </tr>
            ))}
          </tbody></table></div>
        )}
      </Panel>
      {!app && data.platform.length > 0 && <Panel title="On App Platform" side={<span className="mu sm">Shown only; DigitalOcean looks after these</span>}>
        {data.platform.map((d) => <div className="line" key={d.host}><b className="wrap grow">{d.host}</b><Link href={`/platform/${d.appId}`}>{d.app}</Link></div>)}
      </Panel>}
      {form && <DomainForm old={form === 'new' ? undefined : form} app={app} onClose={() => setForm(null)} onDone={(j) => { setForm(null); watch(j); reload() }} />}
    </>
  )
}

function DomainForm({ old, app, onClose, onDone }: { old?: Domain; app?: App; onClose: () => void; onDone: (job: number) => void }) {
  const { data: apps } = useData<App[]>('/apps')
  const { data: servers } = useData<Server[]>('/servers')
  const { data: cf } = useData<Zones>('/cloudflare')
  const [f, set] = useState({
    host: old?.host ?? '', kind: old?.kind ?? 'app', appId: old?.appId || app?.id || 0, serverId: old?.serverId ?? '', port: old?.port || 3000, redirect: old?.redirect ?? '', keepPath: old?.keepPath ?? true,
    proxied: old?.proxied ?? false, authUser: old?.authUser ?? '', authPass: '', noIndex: old?.noIndex ?? false, dns: old?.dns ?? ('' as '' | 'auto' | 'manual'),
  })
  const [lock, setLock] = useState(!!old?.authUser)
  const act = useAction()
  const up = (p: Partial<typeof f>) => set({ ...f, ...p })
  const dns = f.dns || (cf && !cf.connected ? 'manual' : 'auto')
  return (
    <Modal title={old ? old.host : 'Add a domain'} onClose={onClose}>
      <form className="col" onSubmit={(e) => {
        e.preventDefault()
        act.run(async () => {
          const body = { ...f, dns, port: f.kind === 'port' ? f.port : 0, authUser: lock ? f.authUser : '', authPass: lock ? f.authPass : '' }
          onDone((await api<Job>(old ? 'PUT' : 'POST', old ? `/domains/${old.id}` : '/domains', body)).id)
        })
      }}>
        {!old && <Field label="Domain or subdomain"><input className="inp mono" required autoFocus spellCheck={false} value={f.host} onChange={(e) => up({ host: e.target.value })} placeholder="app.example.com" /></Field>}
        {!app && <Field label="Goes to"><select className="inp" value={f.kind} onChange={(e) => up({ kind: e.target.value as Domain['kind'] })}><option value="app">An app in the panel</option><option value="port">A port on a server</option><option value="redirect">Another address (redirect)</option></select></Field>}
        {!app && f.kind === 'app' && <Field label="App"><select className="inp" required value={f.appId || ''} onChange={(e) => up({ appId: +e.target.value })}><option value="">Pick one</option>{apps?.filter((a) => !a.deleted).map((a) => <option key={a.id} value={a.id}>{a.name} ({a.environment})</option>)}</select></Field>}
        {f.kind !== 'app' && <ServerSelect servers={servers} value={f.serverId} set={(serverId) => up({ serverId })} />}
        {f.kind === 'port' && <Field label="Port" hint="Something on that server must listen on 127.0.0.1 at this port."><input className="inp" type="number" min={1} max={65535} value={f.port} onChange={(e) => up({ port: +e.target.value })} /></Field>}
        {f.kind === 'redirect' && <><Field label="Send people to"><input className="inp mono" type="url" required value={f.redirect} onChange={(e) => up({ redirect: e.target.value })} placeholder="https://example.com" /></Field><Check on={f.keepPath} set={(keepPath) => up({ keepPath })}>Keep the rest of the address, so /pricing goes to /pricing</Check></>}
        <Field label="DNS record" hint={cf && !cf.connected ? <>Connect Cloudflare in <Link href="/settings">Settings</Link> to have records made for you.</> : 'A record that exists already is never replaced without asking.'}>
          <select className="inp" value={dns} onChange={(e) => up({ dns: e.target.value as 'auto' | 'manual' })}><option value="auto" disabled={cf ? !cf.connected : false}>Made by the panel in Cloudflare</option><option value="manual">I set it myself (no certificate from the panel)</option></select>
        </Field>
        {dns === 'auto' && <Check on={f.proxied} set={(proxied) => up({ proxied })}>Send traffic through Cloudflare's proxy</Check>}
        <Check on={f.noIndex} set={(noIndex) => up({ noIndex })}>Hide from search engines</Check>
        <Check on={lock} set={setLock}>Ask visitors for a password</Check>
        {lock && <div className="fields"><Field label="User name"><input className="inp" required autoComplete="off" value={f.authUser} onChange={(e) => up({ authUser: e.target.value })} /></Field><Field label="Password" hint={old?.authUser ? 'Leave empty to keep the one there is.' : undefined}><input className="inp" type="password" autoComplete="new-password" required={!old?.authUser} value={f.authPass} onChange={(e) => up({ authPass: e.target.value })} /></Field></div>}
        <Err text={act.error} />
        <div><button className="btn pri" disabled={act.busy}>{old ? 'Save' : 'Add domain'}</button></div>
      </form>
    </Modal>
  )
}

/** Servers the panel may change. */
export function ServerSelect({ servers, value, set, label = 'Server' }: { servers: Server[] | null; value: string; set: (id: string) => void; label?: string }) {
  return (
    <Field label={label}><select className="inp" required value={value} onChange={(e) => set(e.target.value)}><option value="">Pick one</option>
      {servers?.filter((s) => s.enrolled && !s.destroyed).map((s) => <option key={s.id} value={s.id} disabled={!s.online || s.hello.mode === 'watch'}>{s.name}{!s.online ? ' (offline)' : s.hello.mode === 'watch' ? ' (watch-only)' : ''}</option>)}
    </select></Field>
  )
}

interface Rec { id: string; type: string; name: string; content: string; ttl: number; proxied: boolean; priority?: number; comment: string }

function ZoneList() {
  const { data, error, reload } = useData<Zones>('/cloudflare')
  const [open, setOpen] = useState<Zone | null>(null)
  return (
    <Panel title="Cloudflare zones">
      {!data ? <Loading error={error} retry={reload} /> : !data.connected ? <div className="empty"><span>Connect Cloudflare and the panel makes DNS records and certificates for you.</span><Link className="btn pri" href="/settings">Connect</Link></div>
        : !data.zones?.length ? <div className="empty">The token doesn't reach any zones.</div>
        : data.zones.map((z) => <div className="line" key={z.id} style={{ alignItems: 'center' }}><Tone level={z.status === 'active' ? 'ok' : 'wa'}><b>{z.name}</b></Tone><span className="grow mu sm wrap">{z.status !== 'active' && `${z.status}: set the name servers to ${z.name_servers?.join(', ')}`}</span><button className="btn sm" onClick={() => setOpen(z)}>Records</button></div>)}
      {open && <Records zone={open} onClose={() => setOpen(null)} />}
    </Panel>
  )
}

function Records({ zone, onClose }: { zone: Zone; onClose: () => void }) {
  const { data, error } = useData<{ records: Rec[] | null; ssl: string }>(`/cloudflare/${zone.id}/records`)
  const [q, setQ] = useState('')
  const list = data?.records?.filter((r) => `${r.type} ${r.name} ${r.content}`.toLowerCase().includes(q.toLowerCase())) ?? []
  return (
    <Modal title={`Records of ${zone.name}`} onClose={onClose} wide>
      {data && ['off', 'flexible'].includes(data.ssl) && <div className="note wa">Cloudflare's SSL mode is {data.ssl} for this zone, so traffic between Cloudflare and your servers isn't encrypted. Set it to Full (strict) in Cloudflare; the panel's certificates work with that.</div>}
      <input className="inp" aria-label="Filter records" placeholder="Filter" value={q} onChange={(e) => setQ(e.target.value)} />
      {!data ? <Loading error={error} /> : <div className="scroll" style={{ maxHeight: 440 }}><table><thead><tr><th>Type</th><th>Name</th><th>Content</th><th /></tr></thead><tbody>{list.map((r) => (
        <tr key={r.id}><td className="mono">{r.type}</td><td className="mono" style={{ whiteSpace: 'nowrap' }}>{r.name}</td><td className="mono wrap">{r.priority !== undefined && `${r.priority} `}{r.content}</td><td className="end">{r.proxied && <span className="chip">proxied</span>} {r.comment.includes('ItWorkedOnStaging') && <span className="chip ok">panel</span>}</td></tr>
      ))}</tbody></table></div>}
      <span className="mu sm">Shown only. The panel changes just the records marked “panel”; edit others in Cloudflare.</span>
    </Modal>
  )
}

