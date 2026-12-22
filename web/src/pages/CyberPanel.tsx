import { useState } from 'react'
import { ago, api, post, useData, type CyberBox, type CyberSite, type CyberSites, type CyberStatus, type Job, type Server, type Zones } from '../api'
import { Check, Code2FA, Err, Field, Icon, Link, Loading, Modal, Panel, Tone, useAction, useShell } from '../ui'

// Everything on this tab is carried out by the server's own CyberPanel.
export function CyberTab({ s, watching }: { s: Server; watching: boolean }) {
  const { attempt } = useShell()
  const base = `/servers/${s.id}/cyberpanel`
  const { data: st, error, reload } = useData<CyberStatus>(base)
  if (!st) return <Panel title="CyberPanel"><Loading error={error} retry={reload} /></Panel>
  if (!st.connected) return <Connect base={base} name={s.name} watching={watching} done={reload} />
  return (
    <>
      <Panel title="CyberPanel" side={<button className="btn sm" onClick={() => attempt(() => api('DELETE', base), 'Disconnected. CyberPanel itself goes on as before.').then(reload)}>Disconnect</button>}>
        <div className="line"><Tone level="ok">Connected {ago(st.since)}</Tone><span className="mu">{st.version && `version ${st.version}`}</span></div>
        <p className="pad mu sm">The panel asks CyberPanel to do what you do here, so both always show the same. {watching && 'Everything else on this server stays watch-only.'}</p>
      </Panel>
      <Sites s={s} base={base} />
    </>
  )
}

function Connect({ base, name, watching, done }: { base: string; name: string; watching: boolean; done: () => void }) {
  const { toast } = useShell()
  const [f, set] = useState({ token: '', code: '' })
  const act = useAction()
  return (
    <Panel title="Connect CyberPanel" side={<Tone level="">Not connected</Tone>}>
      <form className="pad col" style={{ maxWidth: 640 }} onSubmit={(e) => { e.preventDefault(); act.run(async () => { await post(base, f); toast('CyberPanel is connected.'); done() }) }}>
        <p>This lets the panel add and delete websites, issue SSL and manage mailboxes on {name} by asking its CyberPanel. {watching && 'The server stays watch-only for everything else.'}</p>
        <ol className="mu sm" style={{ paddingLeft: 18 }}>
          <li>In CyberPanel, open Users, then API Access. Pick admin and turn it on.</li>
          <li>Paste the token it shows. CyberPanel 2.x shows none, so enter admin's password there.</li>
        </ol>
        <Field label="API token" hint="The token is checked, then kept on that server only, readable by root. A password is not kept, only the token made from it."><input className="inp mono" type="password" autoComplete="off" required value={f.token} onChange={(e) => set({ ...f, token: e.target.value })} /></Field>
        <div className="note">With API access on, anyone who has the token can use CyberPanel's API from outside too, as far as port 8090 is open. It doesn't work while admin has two-factor sign-in in CyberPanel 3, because the API then wants a new code with every request. The 2FA code below is the one for this panel.</div>
        <Code2FA value={f.code} set={(code) => set({ ...f, code })} />
        <Err text={act.error} /><div><button className="btn pri" disabled={act.busy}>Connect</button></div>
      </form>
    </Panel>
  )
}

const soon = 14 * 864e5
function Cert({ c }: { c: CyberSite['cert'] }) {
  if (!c.until) return <Tone level="wa">None</Tone>
  if (!c.public) return <Tone level="wa">Not trusted by browsers</Tone>
  const left = c.until * 1000 - Date.now()
  return <Tone level={left < 0 ? 'er' : left < soon ? 'wa' : 'ok'}>until {new Date(c.until * 1000).toLocaleDateString()}</Tone>
}

function Sites({ s, base }: { s: Server; base: string }) {
  const { attempt, destroy, watch } = useShell()
  const { data, error, reload } = useData<CyberSites>(`${base}/sites`, ['job'])
  const [add, setAdd] = useState(false)
  const [mail, setMail] = useState('')
  if (!data) return <Panel title="Websites"><Loading error={error} retry={reload} /></Panel>
  const all = data.sites.flatMap((x) => [x, ...(x.children ?? [])])
  const row = (x: CyberSite, parent = '') => (
    <tr key={x.domain}>
      <td style={parent ? { paddingLeft: 32 } : undefined}><b className="wrap">{x.domain}</b><div className="mu sm">{parent ? `child domain of ${parent}` : `${x.package} · ${x.owner}${x.disk ? ` · ${x.disk}` : ''}`}{x.state === 'Suspended' && ' · suspended'}</div></td>
      <td className="sm"><Cert c={x.cert} /></td>
      <td className="end"><span className="row" style={{ justifyContent: 'flex-end', flexWrap: 'nowrap' }}>
        <button className="btn sm" onClick={() => setMail(x.domain)}>Mailboxes</button>
        <button className="btn sm" onClick={() => attempt(async () => watch((await post<Job>(`${base}/ssl`, { domain: x.domain })).id))}>Issue SSL</button>
        <button className="btn sm dan" onClick={() => destroy('cyberpanel.site', `${s.id}:${x.domain}`, reload)}>Delete…</button>
      </span></td>
    </tr>
  )
  return (
    <>
      <Panel title={`Websites (${all.length})`} side={<><button className="btn sm" onClick={reload}>Refresh</button><button className="btn sm" onClick={() => setAdd(true)}><Icon name="plus" size={13} />Website</button></>}>
        {!all.length ? <div className="empty">CyberPanel has no websites yet.</div> : <div className="scroll"><table style={{ minWidth: 720 }}><thead><tr><th>Website</th><th>Certificate</th><th /></tr></thead><tbody>{data.sites.flatMap((x) => [row(x), ...(x.children ?? []).map((c) => row(c, x.domain))])}</tbody></table></div>}
      </Panel>
      {add && <AddSite base={base} data={data} onClose={() => setAdd(false)} />}
      {mail && <Boxes s={s} base={base} domain={mail} onClose={() => setMail('')} />}
    </>
  )
}

function AddSite({ base, data, onClose }: { base: string; data: CyberSites; onClose: () => void }) {
  const { watch } = useShell()
  const { data: cf } = useData<Zones>('/cloudflare')
  const [f, set] = useState({ domain: '', parent: '', package: data.packages[0] ?? '', php: data.php[0] ?? '', email: '', dns: false })
  const act = useAction()
  const up = (p: Partial<typeof f>) => set({ ...f, ...p })
  return (
    <Modal title="Add a website in CyberPanel" onClose={onClose}>
      <form className="col" onSubmit={(e) => { e.preventDefault(); act.run(async () => { const j = await post<Job>(`${base}/sites`, f); onClose(); watch(j.id) }) }}>
        <Field label="Domain"><input className="inp mono" autoFocus required spellCheck={false} value={f.domain} onChange={(e) => up({ domain: e.target.value })} placeholder="example.com" /></Field>
        <Field label="Kind"><select className="inp" value={f.parent} onChange={(e) => up({ parent: e.target.value })}><option value="">A website of its own</option>{data.sites.map((x) => <option key={x.domain} value={x.domain}>Child domain of {x.domain}</option>)}</select></Field>
        <div className="fields">
          <Field label="PHP"><select className="inp" required value={f.php} onChange={(e) => up({ php: e.target.value })}>{data.php.map((v) => <option key={v}>{v}</option>)}</select></Field>
          {!f.parent && <Field label="Package"><select className="inp" required value={f.package} onChange={(e) => up({ package: e.target.value })}>{data.packages.map((v) => <option key={v}>{v}</option>)}</select></Field>}
        </div>
        {!f.parent && <Field label="Owner's email" hint="CyberPanel uses it for the certificate."><input className="inp" type="email" required value={f.email} onChange={(e) => up({ email: e.target.value })} /></Field>}
        <Check on={f.dns} set={(dns) => up({ dns })} disabled={!cf?.connected}>Point the domain to this server in Cloudflare first{cf && !cf.connected && <span className="mu"> (connect Cloudflare in <Link href="/settings">Settings</Link>)</span>}<span className="mu sm" style={{ display: 'block' }}>Without a record that leads here, CyberPanel can't get a certificate. A record that exists already is never replaced.</span></Check>
        <Err text={act.error} /><div><button className="btn pri" disabled={act.busy}>Add website</button></div>
      </form>
    </Modal>
  )
}

function Boxes({ s, base, domain, onClose }: { s: Server; base: string; domain: string; onClose: () => void }) {
  const { destroy, toast } = useShell()
  const { data, error, reload } = useData<CyberBox[]>(`${base}/boxes?domain=${encodeURIComponent(domain)}`)
  const [edit, setEdit] = useState<string | null>(null) // null: closed, '': new
  const [f, set] = useState({ name: '', password: '' })
  const act = useAction()
  const open = (a: string) => { setEdit(a); set({ name: '', password: '' }) }
  const make = () => { const c = 'abcdefghjkmnpqrstuvwxyzABCDEFGHJKMNPQRSTUVWXYZ23456789'; set({ ...f, password: [...crypto.getRandomValues(new Uint32Array(20))].map((n) => c[n % c.length]).join('') }) }
  return (
    <Modal title={`Mailboxes of ${domain}`} onClose={onClose} wide>
      {!data ? <Loading error={error} retry={reload} /> : !data.length ? <div className="mu">No mailboxes yet.</div> : data.map((b) => (
        <div className="row between" key={b.address}><span className="grow wrap"><b>{b.address}</b> <span className="mu sm">{b.disk}</span></span><button className="btn sm" onClick={() => open(b.address)}>New password</button><button className="btn sm dan" onClick={() => { onClose(); destroy('cyberpanel.box', `${s.id}:${b.address}`) }}>Delete…</button></div>
      ))}
      {edit === null ? data && <div><button className="btn" onClick={() => open('')}><Icon name="plus" size={13} />Mailbox</button></div> : (
        <form className="col" style={{ borderTop: '1px solid var(--bd)', paddingTop: 14 }} onSubmit={(e) => { e.preventDefault(); act.run(async () => { await api(edit ? 'PUT' : 'POST', `${base}/boxes`, { address: edit || `${f.name}@${domain}`, password: f.password }); toast(edit ? 'The password is changed.' : 'The mailbox is there.'); setEdit(null); reload() }) }}>
          <b>{edit ? `New password for ${edit}` : 'New mailbox'}</b>
          {!edit && <Field label={`Name, before @${domain}`}><input className="inp mono" required autoFocus value={f.name} onChange={(e) => set({ ...f, name: e.target.value })} placeholder="hello" /></Field>}
          <Field label="Password" hint="At least 10 characters. It is not shown again."><input className="inp mono" autoComplete="new-password" required minLength={10} maxLength={72} value={f.password} onChange={(e) => set({ ...f, password: e.target.value })} /></Field>
          <div><button type="button" className="btn sm" onClick={make}>Make one up</button></div>
          <Err text={act.error} /><div className="row"><button className="btn pri" disabled={act.busy}>{edit ? 'Change password' : 'Add mailbox'}</button><button type="button" className="btn" onClick={() => setEdit(null)}>Cancel</button></div>
        </form>
      )}
    </Modal>
  )
}
