import { useState } from 'react'
import { ago, api, bytes, post, useData, type Guard, type Job, type Security, type Server, type Stack, type Survey } from '../api'
import { Check, Err, Field, Icon, Loading, Panel, Tone, useAction, useShell } from '../ui'

const words = (s: string) => s.split(/[\s,]+/).filter(Boolean)

// --- installed software, firewall and system settings

export function SetupTab({ s, watching }: { s: Server; watching: boolean }) {
  const { attempt, destroy, watch } = useShell()
  const base = `/servers/${s.id}`
  const stack = useData<Stack>(`${base}/stack`, ['job'])
  const sec = useData<Security>(`${base}/security`, ['job'])
  const [pick, setPick] = useState('8.4')
  const install = (st: Partial<Stack>) => attempt(async () => watch((await post<Job>(`${base}/stack`, { nginx: false, php: [], mariadb: false, redis: false, ...st })).id))
  const part = (name: string, about: string, has: boolean, st: Partial<Stack>) => (
    <div className="line" style={{ alignItems: 'center' }}><span className="grow"><b>{name}</b><div className="mu sm">{about}</div></span>{has ? <Tone level="ok">Installed</Tone> : <button className="btn sm" disabled={watching} onClick={() => install(st)}>Install</button>}</div>
  )
  const have = stack.data?.php ?? []
  return (
    <>
      <Panel title="Software" side={<span className="mu sm">Apps and domains install what they need by themselves</span>}>
        {!stack.data ? <Loading error={stack.error} retry={stack.reload} /> : <>
          {stack.data.caddy ? part('Caddy', 'Web server for domains. It was here before the panel, which adds its own sites to it.', true, {}) : part('Nginx', 'Web server for domains', stack.data.nginx, { nginx: true })}
          {part('MariaDB', 'Databases on the server itself', stack.data.mariadb, { mariadb: true })}
          {part('Redis', 'Object cache for WordPress', stack.data.redis, { redis: true })}
          <div className="line" style={{ alignItems: 'center' }}><span className="grow"><b>PHP</b><div className="mu sm">{stack.data.caddy ? 'Needs Nginx, so not on a server where Caddy serves the web' : 'Versions run side by side'}</div></span>{have.map((v) => <span key={v} className="chip ok">{v}</span>)}
            <select className="inp" style={{ width: 76 }} aria-label="PHP version" value={pick} onChange={(e) => setPick(e.target.value)}>{['8.5', '8.4', '8.3', '8.2', '8.1'].map((v) => <option key={v}>{v}</option>)}</select><button className="btn sm" disabled={watching || stack.data.caddy || have.includes(pick)} onClick={() => install({ php: [pick] })}>Install</button></div>
        </>}
      </Panel>
      {sec.data ? <SecurityForm key={JSON.stringify(sec.data)} s={s} now={sec.data} watching={watching} /> : <Panel title="Firewall and system"><Loading error={sec.error} retry={sec.reload} /></Panel>}
      <Panel title="Maintenance">
        <div className="line" style={{ alignItems: 'center' }}><span className="grow"><b>Agent</b><div className="mu sm">{s.outdated ? 'The panel has another version. Apps keep running during the update.' : 'Up to date'} · {s.hello.version}</div></span>{s.outdated && <button className="btn sm" onClick={() => attempt(async () => watch((await post<Job>(`${base}/update`)).id))}>Update agent</button>}</div>
        <div className="line" style={{ alignItems: 'center' }}><span className="grow"><b>Restart the server</b><div className="mu sm">Everything on it is down for about a minute</div></span><button className="btn sm dan" disabled={watching} onClick={() => destroy('server.reboot', s.id)}>Restart…</button></div>
      </Panel>
    </>
  )
}

function SecurityForm({ s, now, watching }: { s: Server; now: Security; watching: boolean }) {
  const { watch } = useShell()
  const [f, set] = useState(now)
  const [from, setFrom] = useState(now.sshFrom?.join('\n') ?? '')
  const [also, setAlso] = useState(now.also?.join(', ') ?? '')
  const act = useAction()
  const up = (p: Partial<Security>) => set({ ...f, ...p })
  const open = new Set([now.sshPort, f.sshPort, ...(f.web === 'none' ? [] : [80, 443]), ...words(also).map(Number)])
  const cut = (now.listening ?? []).filter((l) => !open.has(l.port) && !(now.firewall && now.rules?.some((r) => new RegExp(`\\b${l.port}\\b`).test(r))))
  return (
    <Panel title="Firewall and system" side={<Tone level={now.firewall ? 'ok' : 'wa'}>{now.firewall ? 'Firewall on' : 'Firewall off'}</Tone>}>
      <form className="pad col" onSubmit={(e) => { e.preventDefault(); act.run(async () => watch((await api<Job>('PUT', `/servers/${s.id}/security`, { ...f, sshFrom: words(from), also: words(also).map(Number) })).id)) }}>
        <fieldset disabled={watching} className="col plain">
          <Check on={f.firewall} set={(firewall) => up({ firewall })}>Firewall: close every port except the ones below</Check>
          {f.firewall && <>
            <div className="fields">
              <Field label={`SSH (port ${f.sshPort}) from`} hint="One address or network per line. Empty means from anywhere."><textarea className="inp" rows={3} value={from} onChange={(e) => setFrom(e.target.value)} placeholder="203.0.113.4" /></Field>
              <div className="col"><Field label="Web ports 80 and 443"><select className="inp" value={f.web} onChange={(e) => up({ web: e.target.value as Security['web'] })}><option value="all">Open to everyone</option><option value="cloudflare">Only from Cloudflare</option><option value="none">Closed</option></select></Field>
                <Field label="Other open ports"><input className="inp mono" value={also} onChange={(e) => setAlso(e.target.value)} placeholder="8443, 5000" /></Field></div>
            </div>
            {f.web === 'cloudflare' && <div className="note wa">Domains that don't go through Cloudflare's proxy stop working with this.</div>}
            {cut.length > 0 && <div className="note wa">These answer from outside now and would be closed: {cut.map((l) => `${l.port} (${l.program})`).join(', ')}. The mail ports stay open on a mail server from this panel.</div>}
            {!!now.rules?.length && <details><summary className="mu sm">The rules as they are now</summary><pre className="mono pre">{now.rules.join('\n')}</pre></details>}
          </>}
          <Field label="SSH port" hint="The panel's agent doesn't use SSH, so it stays connected whatever you pick."><input className="inp mono" style={{ maxWidth: 120 }} type="number" min={1} max={65535} required value={f.sshPort} onChange={(e) => up({ sshPort: +e.target.value })} /></Field>
          {f.sshPort !== now.sshPort && <div className="note wa">SSH moves from port {now.sshPort} to {f.sshPort}. If a DigitalOcean cloud firewall is in front of this server, open {f.sshPort} there first; the panel can't see it. Connect with <span className="mono">ssh -p {f.sshPort}</span> afterwards. If SSH doesn't answer on the new port, it stays on the old one.</div>}
          <Check on={f.sshKeysOnly} set={(sshKeysOnly) => up({ sshKeysOnly })} disabled={!now.hasKeys && !now.sshKeysOnly}>SSH with keys only, no passwords{!now.hasKeys && !now.sshKeysOnly && <span className="mu"> (add an SSH key on the server first)</span>}</Check>
          <Check on={f.autoUpdates} set={(autoUpdates) => up({ autoUpdates })}>Install security updates by themselves</Check>
          <div className="fields">
            <Field label="Restart for updates at" hint="Server time. Empty means never."><input className="inp" type="time" value={f.rebootAt} disabled={!f.autoUpdates} onChange={(e) => up({ rebootAt: e.target.value })} /></Field>
            <Field label="Swap, MB"><input className="inp" type="number" min={0} max={32768} value={f.swapMB} onChange={(e) => up({ swapMB: +e.target.value })} /></Field>
            <Field label="Time zone"><input className="inp" list="zones" value={f.timezone} onChange={(e) => up({ timezone: e.target.value })} /><datalist id="zones">{(Intl as any).supportedValuesOf?.('timeZone').map((z: string) => <option key={z} value={z} />)}</datalist></Field>
            <Field label="Hostname"><input className="inp mono" value={f.hostname} onChange={(e) => up({ hostname: e.target.value })} /></Field>
          </div>
          <Err text={act.error} />
          <div className="row"><button className="btn pri" disabled={act.busy}>Apply</button><span className="mu sm">The agent dials out, so it stays connected and you can change this back here.</span></div>
        </fieldset>
      </form>
    </Panel>
  )
}

// --- fail2ban

const JAILS: [string, string, string][] = [['ssh', 'SSH', 'Wrong passwords and keys on SSH'], ['web', 'Website logins', 'Password-protected sites and WordPress logins'], ['scan', 'Scanners', 'Requests for .env, .git, phpMyAdmin and the like'], ['mail', 'Mail logins', 'Wrong mail passwords'], ['repeat', 'Repeat offenders', 'Blocked several times in a day: out for a week, on every port']]
const REAL: Record<string, string> = { sshd: 'SSH', 'iwos-web': 'Website logins', 'iwos-scan': 'Scanners', postfix: 'Mail, incoming', 'postfix-sasl': 'Mail, sending', dovecot: 'Mail, reading', recidive: 'Repeat offenders' }
const LENGTHS: [number, string][] = [[10, '10 minutes'], [60, '1 hour'], [1440, '1 day'], [10080, '1 week'], [43200, '30 days']]

export function GuardTab({ s, watching }: { s: Server; watching: boolean }) {
  const { data, error, reload } = useData<{ guard: Guard; you: string }>(`/servers/${s.id}/guard`, ['job'])
  if (!data) return <Panel title="Break-in protection"><Loading error={error} retry={reload} /></Panel>
  return <><GuardForm key={JSON.stringify({ ...data.guard, state: 0 })} s={s} g={data.guard} you={data.you} watching={watching} /><Bans s={s} g={data.guard} watching={watching} reload={reload} /></>
}

function GuardForm({ s, g, you, watching }: { s: Server; g: Guard; you: string; watching: boolean }) {
  const { watch } = useShell()
  const [f, set] = useState({ ...g, maxRetry: g.maxRetry || 5, findMins: g.findMins || 10, banMins: g.banMins || 60, jails: g.jails?.length ? g.jails : ['ssh', 'web', 'repeat'] })
  const [ignore, setIgnore] = useState(g.ignore?.join('\n') ?? '')
  const act = useAction()
  const foreign = g.state?.some((j) => j.external)
  return (
    <Panel title="Break-in protection" side={<Tone level={g.on ? 'ok' : ''}>{g.on ? 'On' : 'Off'}</Tone>}>
      <form className="pad col" onSubmit={(e) => { e.preventDefault(); act.run(async () => watch((await api<Job>('PUT', `/servers/${s.id}/guard`, { ...f, ignore: words(ignore) })).id)) }}>
        <fieldset disabled={watching} className="col plain">
          {foreign && <div className="note">This server has fail2ban rules that were set up by hand. They stay as they are and are shown below.</div>}
          <Check on={f.on} set={(on) => set({ ...f, on })}>Block addresses that keep failing to get in (fail2ban)</Check>
          {f.on && <>
            <div className="fields">{JAILS.map(([k, name, about]) => <Check key={k} on={f.jails.includes(k)} set={(v) => set({ ...f, jails: v ? [...f.jails, k] : f.jails.filter((j) => j !== k) })}><b style={{ fontWeight: 500 }}>{name}</b><span className="mu sm" style={{ display: 'block' }}>{about}</span></Check>)}</div>
            <div className="fields">
              <Field label="Failed tries"><input className="inp" type="number" min={2} max={100} value={f.maxRetry} onChange={(e) => set({ ...f, maxRetry: +e.target.value })} /></Field>
              <Field label="Within, minutes"><input className="inp" type="number" min={1} max={1440} value={f.findMins} onChange={(e) => set({ ...f, findMins: +e.target.value })} /></Field>
              <Field label="Block for"><select className="inp" value={f.banMins} onChange={(e) => set({ ...f, banMins: +e.target.value })}>{[...LENGTHS, ...(LENGTHS.some(([m]) => m === f.banMins) ? [] : [[f.banMins, `${f.banMins} minutes`] as [number, string]])].map(([m, l]) => <option key={m} value={m}>{l}</option>)}</select></Field>
            </div>
            <Field label="Never block" hint="One address or network per line."><textarea className="inp" rows={3} value={ignore} onChange={(e) => setIgnore(e.target.value)} /></Field>
            {!words(ignore).includes(you) && <div className="row"><span className="mu sm">You come from {you} as far as the panel can see.</span><button type="button" className="btn sm" onClick={() => setIgnore(`${ignore.trim()}\n${you}`.trim())}>Never block me</button></div>}
          </>}
          <Err text={act.error} /><div><button className="btn pri" disabled={act.busy}>Save</button></div>
        </fieldset>
      </form>
    </Panel>
  )
}

function Bans({ s, g, watching, reload }: { s: Server; g: Guard; watching: boolean; reload: () => void }) {
  const { attempt } = useShell()
  const [ip, setIP] = useState('')
  const [jail, setJail] = useState('')
  const jails = g.state ?? []
  const name = (j: string) => REAL[j] ?? j
  const ban = (j: string, addr: string, on: boolean) => attempt(() => post(`/servers/${s.id}/guard/ban`, { jail: j, ip: addr, ban: on }), on ? `${addr} is blocked.` : `${addr} can come in again.`).then((ok) => { if (ok) { setIP(''); reload() } })
  if (!jails.length) return null
  const all = jails.flatMap((j) => (j.banned ?? []).map((b) => ({ j: j.name, b })))
  return (
    <Panel title={`Blocked now (${all.length})`} side={<button className="btn sm" onClick={reload}>Refresh</button>}>
      <div className="scroll"><table><thead><tr><th>Protection</th><th>Failures being counted</th><th>Blocked since it started</th></tr></thead><tbody>{jails.map((j) => <tr key={j.name}><td><b>{name(j.name)}</b> {j.external && <span className="chip">set up by hand</span>}</td><td className="mono">{j.failed}</td><td className="mono">{j.total}</td></tr>)}</tbody></table></div>
      {all.map(({ j, b }) => <div className="line" key={j + b} style={{ alignItems: 'center' }}><span className="mono grow">{b}</span><span className="mu sm">{name(j)}</span><button className="btn sm" disabled={watching} onClick={() => ban(j, b, false)}>Unblock</button></div>)}
      {!watching && <form className="pad row" onSubmit={(e) => { e.preventDefault(); ban(jail || jails[0].name, ip, true) }}><input className="inp mono" style={{ width: 200 }} aria-label="Address to block" placeholder="203.0.113.4" required value={ip} onChange={(e) => setIP(e.target.value)} /><select className="inp" style={{ width: 170 }} aria-label="Protection" value={jail || jails[0].name} onChange={(e) => setJail(e.target.value)}>{jails.map((j) => <option key={j.name} value={j.name}>{name(j.name)}</option>)}</select><button className="btn">Block</button></form>}
    </Panel>
  )
}

// --- what was there before the panel

export function SurveyTab({ s }: { s: Server }) {
  const { data: v, error, reload } = useData<Survey>(`/servers/${s.id}/survey`)
  if (!v) return <Panel title="Already here">{error ? <Loading error={error} retry={reload} /> : <div className="empty" role="status">Looking around the server…</div>}</Panel>
  const sites = v.sites ?? [], apps = v.apps ?? [], dbs = v.databases ?? [], ports = v.ports ?? []
  return (
    <>
      <Panel title="Already here" side={<button className="btn sm" onClick={reload}>Look again</button>}>
        <div className="line"><span className="mu" style={{ width: 130, flex: 'none' }}>Control panel</span><b>{v.panel || 'None found'}</b></div>
        <div className="line"><span className="mu" style={{ width: 130, flex: 'none' }}>Web server</span>{v.web?.join(', ') || 'None found'}</div>
        <div className="line"><span className="mu" style={{ width: 130, flex: 'none' }}>Firewall</span>{v.firewall || 'None found'}</div>
        <div className="line"><span className="mu" style={{ width: 130, flex: 'none' }}>Mail</span><span className="wrap">{v.mail ? <>{v.mail.software?.join(', ')} · {v.mail.boxes} mailboxes{!!v.mail.domains?.length && <> for {v.mail.domains.join(', ')}</>}</> : 'None found'}</span></div>
        <div className="line"><span className="mu" style={{ width: 130, flex: 'none' }}>Open to outside</span><span className="wrap mono">{ports.map((p) => `${p.port} ${p.program}`).join(', ') || 'Nothing'}</span></div>
      </Panel>
      {v.notes?.map((n) => <div key={n} className="note">{n}</div>)}
      <Panel title={`Websites (${sites.length})`}>{!sites.length ? <div className="empty">None found.</div> : <div className="scroll"><table style={{ minWidth: 760 }}><thead><tr><th>Site</th><th>Served by</th><th>What</th><th>Certificate</th></tr></thead><tbody>{sites.map((x) => (
        <tr key={x.config + x.host}><td><b className="wrap">{x.host}</b>{!!x.aliases?.length && <div className="mu sm wrap">also {x.aliases.join(', ')}</div>}</td><td>{x.server}<div className="mono mu wrap">{x.config}</div></td>
          <td className="wrap">{x.wordpress && `WordPress ${x.wordpress}`}{x.php && ` PHP ${x.php}`}{x.proxy && `Passes to ${x.proxy}`}<div className="mono mu wrap">{x.root}</div></td>
          <td className="sm">{x.certUntil ? <Tone level={x.certUntil * 1000 < Date.now() ? 'er' : x.certUntil * 1000 < Date.now() + 14 * 864e5 ? 'wa' : 'ok'}>until {new Date(x.certUntil * 1000).toLocaleDateString()}</Tone> : <span className="mu">Not found</span>}</td></tr>
      ))}</tbody></table></div>}</Panel>
      <Panel title={`Running apps (${apps.length})`}>{!apps.length ? <div className="empty">None found.</div> : <div className="scroll"><table style={{ minWidth: 760 }}><thead><tr><th>App</th><th>State</th><th>Folder and command</th><th>Ports</th></tr></thead><tbody>{apps.map((x) => (
        <tr key={x.runner + x.name}><td><b>{x.name}</b><div className="mu sm">{x.runner}{x.user && ` as ${x.user}`}</div></td><td><Tone level={/online|active|running|up/i.test(x.state) ? 'ok' : 'wa'}>{x.state}</Tone>{x.memory > 0 && <div className="mono mu">{bytes(x.memory)}</div>}</td><td className="mono wrap">{x.dir}<div className="mu">{x.start}</div>{x.repo && <div className="mu">{x.repo} · {x.branch}</div>}</td><td className="mono">{x.ports?.join(', ')}</td></tr>
      ))}</tbody></table></div>}</Panel>
      {dbs.length > 0 && <Panel title={`Databases (${dbs.length})`}>{dbs.map((d) => <div className="line" key={d.engine + d.name}><b className="grow wrap">{d.name}</b><span className="mu">{d.engine}</span><span className="mono">{bytes(d.bytes)}</span></div>)}</Panel>}
      <p className="mu sm">Looked {ago(v.at)}. This only reads; nothing here is changed, moved or taken over.</p>
    </>
  )
}

// --- droplet snapshots

export function SnapshotTab({ s }: { s: Server }) {
  const { attempt, watch, destroy } = useShell()
  const { data, error, reload } = useData<{ id: string; name: string; created_at: string; size_gigabytes: number; backup: boolean }[]>(`/servers/${s.id}/snapshots`, ['job'])
  return (
    <Panel title="Droplet snapshots and backups" side={<button className="btn sm" onClick={() => attempt(async () => watch((await post<Job>(`/servers/${s.id}/snapshots`)).id))}><Icon name="plus" size={13} />Take a snapshot</button>}>
      {!data ? <Loading error={error} retry={reload} /> : !data.length ? <div className="empty">No snapshots, and DigitalOcean's own backups are off or haven't run yet. DigitalOcean charges for each snapshot by its size.</div> : data.map((x) => (
        <div className="line" key={x.id} style={{ alignItems: 'center' }}><span className="grow wrap"><b>{x.name}</b> {x.backup && <span className="chip">made by DigitalOcean</span>}<div className="mu sm">{ago(x.created_at)} · {x.size_gigabytes} GB</div></span><button className="btn sm dan" onClick={() => destroy('droplet.restore', `${s.id}:${x.id}`)}>Go back to this…</button></div>
      ))}
      <p className="pad mu sm">Each holds the whole disk. Going back to one replaces everything on the server. Snapshots are deleted in DigitalOcean.</p>
    </Panel>
  )
}
