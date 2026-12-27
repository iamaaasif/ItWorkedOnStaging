import { useState } from 'react'
import { ago, api, post, useData } from '../api'
import { Code2FA, Copy, Err, Field, Loading, Modal, Panel, useAction, useShell } from '../ui'

interface Team {
  people: { id: number; email: string; name: string; role: string; since: number; seen: number }[]
  invites: { id: number; email: string; role: string; by: string; expires: number; address: string }[]
  addresses: { prefix: string; note: string; by: string; at: number }[]
  fixed: string[]; you: string; local: boolean
}

const ROLES = [
  ['viewer', 'Viewer', 'Sees servers, apps, logs, files and activity, without secrets or database content. Changes nothing.'],
  ['developer', 'Developer', 'Also deploys, goes back a version, restarts apps and downloads their files.'],
  ['admin', 'Admin', 'Everything, also secrets, databases and deleting. Not the team, the connected accounts, alerts and backup storage.'],
]

function RolePick({ value, set }: { value: string; set: (r: string) => void }) {
  return <Field label="Role" hint={ROLES.find((r) => r[0] === value)?.[2]}><select className="inp" value={value} onChange={(e) => set(e.target.value)}>{ROLES.map(([k, name]) => <option key={k} value={k}>{name}</option>)}</select></Field>
}

export function TeamPanel() {
  const { destroy, attempt } = useShell()
  const { data, error, reload } = useData<Team>('/team', ['audit'])
  const [open, setOpen] = useState<'' | 'invite' | 'address'>('')
  const [edit, setEdit] = useState<Team['people'][0] | null>(null)
  const [link, setLink] = useState<{ email: string; url: string } | null>(null)
  if (!data) return <Panel title="Team"><Loading error={error} retry={reload} /></Panel>
  return (
    <>
      <Panel title="Team" side={<button className="btn sm" onClick={() => setOpen('invite')}>Invite someone</button>}>
        {data.people.map((m) => (
          <div className="line" key={m.id}>
            <span className="grow wrap"><b>{m.name}</b><div className="mu sm">{m.email} · {m.role}{m.seen > 0 && ` · active ${ago(m.seen)}`}</div></span>
            {m.role !== 'owner' && <span className="row"><button className="btn sm" onClick={() => setEdit(m)}>Change role</button><button className="btn sm dan" onClick={() => destroy('team.remove', String(m.id), reload)}>Remove…</button></span>}
          </div>
        ))}
        {data.invites.map((i) => (
          <div className="line" key={'i' + i.id}>
            <span className="grow wrap">{i.email}<div className="mu sm">Invited as {i.role}{i.address && `, from ${i.address}`} · until {new Date(i.expires * 1000).toLocaleString()}</div></span>
            <button className="btn sm" onClick={() => attempt(async () => { await api('DELETE', `/team/invites/${i.id}`); reload() }, 'Invitation taken back.')}>Take back</button>
          </div>
        ))}
      </Panel>
      {!data.local && data.fixed.length > 0 && <Panel title="Who can open the panel" side={<button className="btn sm" onClick={() => setOpen('address')}>Add an address</button>}>
        <p className="mu sm pad" style={{ paddingBottom: 4 }}>Only these addresses reach the sign-in page. You are at <span className="mono">{data.you}</span>.</p>
        {data.fixed.map((f) => <div className="line" key={f}><span className="grow mono wrap">{f}</span><span className="mu sm">Set on the panel's server</span></div>)}
        {data.addresses.map((a) => (
          <div className="line" key={a.prefix}>
            <span className="grow wrap"><span className="mono">{a.prefix}</span><div className="mu sm">{a.note || 'No note'} · added by {a.by}, {ago(a.at)}</div></span>
            <button className="btn sm" onClick={() => attempt(async () => { await api('DELETE', '/team/addresses', { prefix: a.prefix }); reload() }, 'Address removed.')}>Remove</button>
          </div>
        ))}
      </Panel>}
      {open === 'invite' && <Invite fence={!data.local && data.fixed.length > 0} onClose={() => setOpen('')} onDone={(l) => { setOpen(''); setLink(l); reload() }} />}
      {open === 'address' && <Address onClose={() => setOpen('')} onDone={() => { setOpen(''); reload() }} />}
      {edit && <Role member={edit} onClose={() => setEdit(null)} onDone={() => { setEdit(null); reload() }} />}
      {link && <Modal title="Send them this link" onClose={() => setLink(null)}>
        <span className="mu">It lets {link.email} choose a password and turn on 2FA. It works once, for 3 days, and is shown only now. Send it to them privately.</span>
        <Copy text={link.url} />
      </Modal>}
    </>
  )
}

function Invite({ fence, onClose, onDone }: { fence: boolean; onClose: () => void; onDone: (l: { email: string; url: string }) => void }) {
  const [f, set] = useState({ email: '', role: 'developer', address: '', code: '' })
  const act = useAction()
  return (
    <Modal title="Invite someone" onClose={onClose}>
      <form className="col" onSubmit={(e) => { e.preventDefault(); act.run(async () => { const r = await post<{ token: string }>('/team/invites', f); onDone({ email: f.email, url: `${location.origin}/join#${r.token}` }) }) }}>
        <Field label="Email"><input className="inp" type="email" required autoFocus value={f.email} onChange={(e) => set({ ...f, email: e.target.value })} /></Field>
        <RolePick value={f.role} set={(role) => set({ ...f, role })} />
        {fence && <Field label="Their IP address" hint="The panel only opens from addresses on its list. If you don't know theirs, leave this empty and send the link: the page they get shows the address to send you. Add it under Who can open the panel."><input className="inp mono" value={f.address} onChange={(e) => set({ ...f, address: e.target.value })} placeholder="203.0.113.7" /></Field>}
        <Code2FA value={f.code} set={(code) => set({ ...f, code })} />
        <Err text={act.error} />
        <div><button className="btn pri" disabled={act.busy}>Make the invitation</button></div>
      </form>
    </Modal>
  )
}

function Address({ onClose, onDone }: { onClose: () => void; onDone: () => void }) {
  const [f, set] = useState({ address: '', note: '', code: '' })
  const act = useAction()
  return (
    <Modal title="Add an address" onClose={onClose}>
      <form className="col" onSubmit={(e) => { e.preventDefault(); act.run(async () => { await post('/team/addresses', f); onDone() }) }}>
        <Field label="Address or network" hint="It only lets them reach the sign-in page. They still need a login. Home connections can get a new address now and then."><input className="inp mono" required autoFocus value={f.address} onChange={(e) => set({ ...f, address: e.target.value })} placeholder="203.0.113.7 or 203.0.113.0/24" /></Field>
        <Field label="Whose it is"><input className="inp" maxLength={100} value={f.note} onChange={(e) => set({ ...f, note: e.target.value })} placeholder="Office" /></Field>
        <Code2FA value={f.code} set={(code) => set({ ...f, code })} />
        <Err text={act.error} />
        <div><button className="btn pri" disabled={act.busy}>Add</button></div>
      </form>
    </Modal>
  )
}

function Role({ member, onClose, onDone }: { member: Team['people'][0]; onClose: () => void; onDone: () => void }) {
  const [role, setRole] = useState(member.role)
  const [code, setCode] = useState('')
  const act = useAction()
  return (
    <Modal title={`Role of ${member.name}`} onClose={onClose}>
      <form className="col" onSubmit={(e) => { e.preventDefault(); act.run(async () => { await api('PUT', `/team/${member.id}`, { role, code }); onDone() }) }}>
        <RolePick value={role} set={setRole} />
        <Code2FA value={code} set={setCode} />
        <Err text={act.error} />
        <div><button className="btn pri" disabled={act.busy || role === member.role}>Change</button></div>
      </form>
    </Modal>
  )
}
