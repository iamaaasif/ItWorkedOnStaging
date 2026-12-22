import { useState } from 'react'
import { ago, api, bytes, post, useData, type Job, type MailCheck, type MailServer, type MailStatus, type Server } from '../api'
import { Check, Copy, Err, Field, Icon, Link, LiveLog, Loading, Modal, Panel, Tone, useAction, useShell } from '../ui'
import { ServerSelect } from './Domains'

export function MailPage() {
  const { data, error, reload } = useData<MailServer[]>('/mail', ['job', 'domain'])
  const [setup, setSetup] = useState(false)
  if (!data) return <Loading error={error} retry={reload} />
  return (
    <>
      <div className="row between"><h1>Mail</h1><button className="btn pri" onClick={() => setSetup(true)}><Icon name="plus" size={14} />Set up a server</button></div>
      {!data.length && <section className="pn empty"><b style={{ color: 'var(--fg)' }}>No mail set up yet</b><span>A server can host mailboxes for your domains, or only send its own mail, such as WordPress notices, through a provider.</span><span>Mail servers the panel didn't set up, such as one from CyberPanel, are left alone. For a server with CyberPanel, its mailboxes are on that server's page under CyberPanel.</span></section>}
      {data.map((m) => <Mail key={m.serverId} m={m} reload={reload} />)}
      {setup && <Setup taken={data.map((m) => m.serverId)} onClose={() => setSetup(false)} />}
    </>
  )
}

function Setup({ m, taken = [], onClose }: { m?: MailServer; taken?: string[]; onClose: () => void }) {
  const { watch } = useShell()
  const { data: servers } = useData<Server[]>('/servers')
  const [serverId, setServer] = useState(m?.serverId ?? '')
  const [host, setHost] = useState(m?.host ?? '')
  const [kind, setKind] = useState(m && !m.host ? 'send' : 'full')
  const [relay, setRelay] = useState(!!m?.relay.host)
  const [r, set] = useState({ host: m?.relay.host ?? '', port: m?.relay.port || 587, user: m?.relay.user ?? '', password: '', from: m?.relay.from ?? '', spf: m?.relay.spf ?? '' })
  const [test, setTest] = useState('')
  const act = useAction()
  const full = kind === 'full'
  const text = (k: 'host' | 'user' | 'password' | 'from' | 'spf', more = {}) => <input className="inp mono" spellCheck={false} autoComplete="off" value={r[k]} onChange={(e) => set({ ...r, [k]: e.target.value })} {...more} />
  return (
    <Modal title={m ? `Mail on ${m.server}` : 'Set up mail'} onClose={onClose}>
      <form className="col" onSubmit={(e) => {
        e.preventDefault()
        act.run(async () => {
          const j = await api<Job>('PUT', `/servers/${serverId}/mail`, { host: full ? host : '', relay: relay || !full ? r : {}, test })
          onClose(); watch(j.id)
        })
      }}>
        {!m && <ServerSelect servers={servers?.filter((s) => !taken.includes(s.id)) ?? null} value={serverId} set={setServer} />}
        <Field label="What for"><select className="inp" value={kind} onChange={(e) => setKind(e.target.value)}><option value="full">Mailboxes for my domains</option><option value="send">Only sending the server's own mail</option></select></Field>
        {full && <><Field label="Name of the mail server" hint="Not used for a website. The panel makes its DNS record and certificate."><input className="inp mono" required value={host} onChange={(e) => setHost(e.target.value)} placeholder="mail.example.com" /></Field>
          <div className="note">Installs Postfix, Dovecot and Rspamd, which need about 1 GB of memory between them. DigitalOcean blocks outgoing mail ports on droplets by default (<a href="https://docs.digitalocean.com/support/why-is-smtp-blocked/" target="_blank" rel="noreferrer">why</a>), so sending from a droplet usually needs a provider.</div>
          <Check on={relay} set={setRelay}>Send outgoing mail through a provider</Check></>}
        {(relay || !full) && <>
          <div className="fields"><Field label="Provider's SMTP server">{text('host', { required: true, placeholder: 'smtp.provider.com' })}</Field><Field label="Port" hint="Use 2525 if 587 is blocked."><input className="inp" type="number" min={1} max={65535} value={r.port} onChange={(e) => set({ ...r, port: +e.target.value })} /></Field></div>
          <div className="fields"><Field label="User">{text('user')}</Field><Field label="Password" hint={m?.relay.host ? 'Leave empty to keep the one there is.' : undefined}>{text('password', { type: 'password' })}</Field></div>
          {full ? <Field label="Provider's SPF part" hint="The provider's setup page shows it.">{text('spf', { placeholder: 'include:spf.provider.com' })}</Field> : <Field label="Mail comes from">{text('from', { required: true, type: 'email', placeholder: 'server@example.com' })}</Field>}
          <Field label="Send a test mail to" hint="Optional."><input className="inp mono" type="email" value={test} onChange={(e) => setTest(e.target.value)} /></Field>
        </>}
        <Err text={act.error} /><div><button className="btn pri" disabled={act.busy}>{m ? 'Save' : 'Set up'}</button></div>
      </form>
    </Modal>
  )
}

function Mail({ m, reload }: { m: MailServer; reload: () => void }) {
  const { attempt, watch, destroy } = useShell()
  const { data: st, error, reload: again } = useData<MailStatus>(`/servers/${m.serverId}/mail/status`, ['job'])
  const [open, setOpen] = useState<'' | 'setup' | 'domain' | 'box' | 'alias' | 'logs'>('')
  const [edit, setEdit] = useState('')
  const [check, setCheck] = useState('')
  const down = st?.services?.filter((s) => s.active !== 'active') ?? []
  const queue = st?.queue ?? []
  return (
    <>
      <Panel title={<>{m.host || m.server} <span className="mu" style={{ fontWeight: 400 }}>{m.host ? `on ${m.server}` : 'sends its own mail'}</span></>} side={<><button className="btn sm" onClick={() => setOpen('logs')}>Mail log</button><button className="btn sm" onClick={() => setOpen('setup')}>Change</button></>}>
        {m.error && <div className="line"><Tone level="er"><span className="wrap">{m.error}</span></Tone></div>}
        <div className="line"><span className="mu" style={{ width: 120, flex: 'none' }}>Services</span>{st ? down.length ? <Tone level="er">{down.map((s) => s.name.replace('.service', '')).join(', ')} not running</Tone> : <Tone level="ok">All running</Tone> : <span className="mu">{error || 'Checking…'}</span>}</div>
        <div className="line"><span className="mu" style={{ width: 120, flex: 'none' }}>Outgoing</span>{m.relay.host ? <span>Through <span className="mono">{m.relay.host}</span></span> : !st ? <span className="mu">Checking…</span> : st.port25 ? <Tone level="ok">Directly</Tone> : <Tone level="wa">Port 25 is blocked, so mail can't leave. Set a provider under Change.</Tone>}</div>
        {m.host && <div className="line"><span className="mu" style={{ width: 120, flex: 'none' }}>Mail apps</span><span className="wrap">Server <span className="mono">{m.host}</span>, IMAP port 993, SMTP port 465, both with TLS. The user name is the full address.</span></div>}
      </Panel>
      {m.host && <div className="half">
        <Panel title="Domains" side={<button className="btn sm" onClick={() => setOpen('domain')}><Icon name="plus" size={13} />Domain</button>}>
          {!m.domains.length ? <div className="empty">Add a domain to give it mailboxes.</div> : m.domains.map((d) => <div className="line" key={d.domain} style={{ alignItems: 'center' }}><b className="grow wrap">{d.domain}</b><button className="btn sm" onClick={() => setCheck(d.domain)}>Check delivery</button><button className="btn sm dan" onClick={() => destroy('mail.domain', d.domain, reload)}>Delete…</button></div>)}
        </Panel>
        <Panel title="Aliases" side={!!m.domains.length && <button className="btn sm" onClick={() => { setEdit(''); setOpen('alias') }}><Icon name="plus" size={13} />Alias</button>}>
          {!m.aliases.length ? <div className="empty">An alias passes mail on to one or more addresses.</div> : m.aliases.map((a) => <div className="line" key={a.from} style={{ alignItems: 'center' }}><span className="grow wrap"><b>{a.from}</b><div className="mu sm">to {a.to.join(', ')}</div></span><button className="btn sm" onClick={() => { setEdit(a.from); setOpen('alias') }}>Edit</button><button className="btn sm dan" onClick={() => destroy('mail.alias', a.from, reload)}>Delete…</button></div>)}
        </Panel>
      </div>}
      {m.host && !!m.domains.length && <Panel title="Mailboxes" side={<button className="btn sm" onClick={() => { setEdit(''); setOpen('box') }}><Icon name="plus" size={13} />Mailbox</button>}>
        {!m.boxes.length ? <div className="empty">No mailboxes yet.</div> : <div className="scroll"><table><thead><tr><th>Address</th><th>Used</th><th>Limit</th><th /></tr></thead><tbody>{m.boxes.map((b) => (
          <tr key={b.address}><td><b className="wrap">{b.address}</b></td><td className="mono">{st ? bytes(st.usage?.[b.address] ?? 0) : ''}</td><td className="mono">{b.quotaMB ? `${b.quotaMB} MB` : 'None'}</td>
            <td className="end"><span className="row" style={{ justifyContent: 'flex-end' }}><button className="btn sm" onClick={() => { setEdit(b.address); setOpen('box') }}>Password and limit</button><button className="btn sm dan" onClick={() => destroy('mail.box', b.address, reload)}>Delete…</button></span></td></tr>
        ))}</tbody></table></div>}
        {!!st?.trashed?.length && <p className="pad mu sm wrap">In the trash for 7 days: {st.trashed.join(', ')}. Add a mailbox with the same address to get its mail back.</p>}
      </Panel>}
      {queue.length > 0 && <Panel title={`Waiting to be sent (${queue.length})`} side={<button className="btn sm" onClick={() => attempt(() => post(`/servers/${m.serverId}/mail/retry`, { id: '' }), 'Trying all of them again.').then(again)}>Try all now</button>}>
        <div className="scroll"><table style={{ minWidth: 640 }}><thead><tr><th>From, to</th><th>Since</th><th>Why it waits</th><th /></tr></thead><tbody>{queue.map((q) => (
          <tr key={q.id}><td className="wrap">{q.from}<div className="mu sm">to {q.to} · {bytes(q.bytes)}</div></td><td className="sm">{ago(q.at)}</td><td className="sm wrap">{q.reason}</td><td className="end"><span className="row" style={{ justifyContent: 'flex-end', flexWrap: 'nowrap' }}><button className="btn sm" onClick={() => attempt(() => post(`/servers/${m.serverId}/mail/retry`, { id: q.id }), 'Trying again.').then(again)}>Retry</button><button className="btn sm dan" onClick={() => destroy('mail.queue', `${m.serverId}:${q.id}`, again)}>Delete…</button></span></td></tr>
        ))}</tbody></table></div>
      </Panel>}
      {open === 'setup' && <Setup m={m} onClose={() => setOpen('')} />}
      {open === 'domain' && <Small title="Add a mail domain" label="Domain" hint="Mailboxes can be made right away. DNS is only changed when you say so, under Check delivery." placeholder="example.com" onClose={() => setOpen('')} save={async (domain) => { const j = await post<Job>('/mail/domains', { serverId: m.serverId, domain }); setOpen(''); watch(j.id) }} />}
      {open === 'box' && <Box m={m} address={edit} onClose={() => setOpen('')} />}
      {open === 'alias' && <Alias m={m} from={edit} onClose={() => setOpen('')} />}
      {open === 'logs' && <Modal title={`Mail log of ${m.server}`} onClose={() => setOpen('')} wide><LiveLog url={`/api/servers/${m.serverId}/mail/logs`} /></Modal>}
      {check && <Delivery domain={check} onClose={() => setCheck('')} />}
    </>
  )
}

function Small({ title, label, hint, placeholder, onClose, save }: { title: string; label: string; hint: string; placeholder: string; onClose: () => void; save: (v: string) => Promise<void> }) {
  const [v, set] = useState('')
  const act = useAction()
  return <Modal title={title} onClose={onClose}><form className="col" onSubmit={(e) => { e.preventDefault(); act.run(() => save(v)) }}><Field label={label} hint={hint}><input className="inp mono" autoFocus required value={v} onChange={(e) => set(e.target.value)} placeholder={placeholder} /></Field><Err text={act.error} /><div><button className="btn pri" disabled={act.busy}>Add</button></div></form></Modal>
}

function Box({ m, address, onClose }: { m: MailServer; address: string; onClose: () => void }) {
  const { watch } = useShell()
  const old = m.boxes.find((b) => b.address === address)
  const [f, set] = useState({ name: '', domain: m.domains[0].domain, password: '', quotaMB: old?.quotaMB ?? 0 })
  const [show, setShow] = useState(!old)
  const act = useAction()
  const make = () => { const c = 'abcdefghjkmnpqrstuvwxyzABCDEFGHJKMNPQRSTUVWXYZ23456789'; set({ ...f, password: [...crypto.getRandomValues(new Uint32Array(20))].map((n) => c[n % c.length]).join('') }); setShow(true) }
  return (
    <Modal title={old ? address : 'New mailbox'} onClose={onClose}>
      <form className="col" onSubmit={(e) => { e.preventDefault(); act.run(async () => { const j = await api<Job>(old ? 'PUT' : 'POST', '/mail/boxes', { address: old ? address : `${f.name}@${f.domain}`, password: f.password, quotaMB: f.quotaMB }); onClose(); watch(j.id) }) }}>
        {!old && <div className="fields"><Field label="Name"><input className="inp mono" required autoFocus value={f.name} onChange={(e) => set({ ...f, name: e.target.value })} placeholder="hello" /></Field><Field label="At"><select className="inp" value={f.domain} onChange={(e) => set({ ...f, domain: e.target.value })}>{m.domains.map((d) => <option key={d.domain}>{d.domain}</option>)}</select></Field></div>}
        <Field label={old ? 'New password' : 'Password'} hint={old ? 'Leave empty to keep the one there is.' : 'At least 10 characters. It is not shown again.'}><input className="inp mono" type={show ? 'text' : 'password'} autoComplete="new-password" required={!old} minLength={10} value={f.password} onChange={(e) => set({ ...f, password: e.target.value })} /></Field>
        <div><button type="button" className="btn sm" onClick={make}>Make one up</button></div>
        <Field label="Size limit, MB" hint="0 means no limit."><input className="inp" type="number" min={0} value={f.quotaMB} onChange={(e) => set({ ...f, quotaMB: +e.target.value })} /></Field>
        <Err text={act.error} /><div><button className="btn pri" disabled={act.busy}>{old ? 'Save' : 'Add mailbox'}</button></div>
      </form>
    </Modal>
  )
}

function Alias({ m, from, onClose }: { m: MailServer; from: string; onClose: () => void }) {
  const { watch } = useShell()
  const old = m.aliases.find((a) => a.from === from)
  const [f, set] = useState({ from, to: old?.to.join('\n') ?? '' })
  const act = useAction()
  return (
    <Modal title={old ? from : 'New alias'} onClose={onClose}>
      <form className="col" onSubmit={(e) => { e.preventDefault(); act.run(async () => { const j = await api<Job>('PUT', '/mail/aliases', { from: f.from, to: f.to.split(/[\s,]+/).filter(Boolean) }); onClose(); watch(j.id) }) }}>
        {!old && <Field label="Mail to" hint="Use @example.com for everything that has no mailbox."><input className="inp mono" required autoFocus value={f.from} onChange={(e) => set({ ...f, from: e.target.value })} placeholder={`info@${m.domains[0].domain}`} /></Field>}
        <Field label="Goes to" hint="One address per line."><textarea className="inp" rows={4} required value={f.to} onChange={(e) => set({ ...f, to: e.target.value })} /></Field>
        <Err text={act.error} /><div><button className="btn pri" disabled={act.busy}>Save</button></div>
      </form>
    </Modal>
  )
}

const tones = { ok: 'ok', missing: 'wa', wrong: 'er', unknown: '' } as const

function Delivery({ domain, onClose }: { domain: string; onClose: () => void }) {
  const { destroy } = useShell()
  const { data, error, reload } = useData<MailCheck[]>(`/mail/check?domain=${encodeURIComponent(domain)}`)
  const [did, setDid] = useState<string[]>([])
  const act = useAction()
  const fix = data?.some((c) => c.type && c.state !== 'ok' && c.type !== 'PTR')
  return (
    <Modal title={`Delivery of ${domain}`} onClose={onClose} wide>
      {!data ? <Loading error={error} retry={reload} /> : data.map((c, i) => (
        <div key={i} className="col tight" style={{ borderBottom: '1px solid var(--bd)', paddingBottom: 10 }}>
          <Tone level={tones[c.state]}><b>{c.what}</b></Tone><span className="mu sm wrap">{c.text}</span>
          {c.state !== 'ok' && c.want && <div className="col tight"><span className="mono mu wrap">{c.type} record for {c.name}</span><Copy text={c.want} /></div>}
        </div>
      ))}
      {did.length > 0 && <div className="note col tight">{did.map((l) => <span key={l} className="wrap">{l}</span>)}</div>}
      <Err text={act.error} />
      {act.error && <div className="note row between"><span className="grow">Moving a domain's mail here means it stops arriving where it goes now. Move the old mail first.</span><button className="btn sm dan" onClick={() => { onClose(); destroy('mail.takeover', domain) }}>Move mail here…</button></div>}
      {data && <div className="row">{fix && <button className="btn pri" disabled={act.busy} onClick={() => act.run(async () => { try { setDid(await post<string[]>('/mail/dns', { domain })) } finally { reload() } })}>Set the records in Cloudflare</button>}<button className="btn" onClick={reload}>Check again</button></div>}
      <span className="mu sm">Gmail also wants less than 0.3% spam reports; watch that in <a href="https://postmaster.google.com" target="_blank" rel="noreferrer">Postmaster Tools</a>. See <a href="https://support.google.com/mail/answer/81126" target="_blank" rel="noreferrer">Google's sender rules</a>. Domains on the panel: <Link href="/domains">Domains</Link>.</span>
    </Modal>
  )
}
