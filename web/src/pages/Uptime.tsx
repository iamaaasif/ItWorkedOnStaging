import { useState } from 'react'
import { ago, api, post, span, useData, when, type Domain } from '../api'
import { Check, Err, Field, Icon, Link, Loading, Modal, Panel, Tone, useAction, useAdmin, useShell } from '../ui'
import { roundUp, TimeChart } from './Chart'

interface Share { n: number; bad: number }
interface SiteCheck { id: number; url: string; host: string; every: number; want: string; paused: boolean; lastAt: number; ms: number; downSince: number; down: boolean; error: string; certUntil: number; day: Share; month: Share }
interface Spell { at: number; n: number; bad: number; ms: number; max: number }

const up = (s: Share) => (!s.n ? 'no data' : s.bad ? `${(Math.floor((10000 * (s.n - s.bad)) / s.n) / 100).toFixed(2)}%` : '100%')
const EVERY = [[60, 'Every minute'], [300, 'Every 5 minutes'], [900, 'Every 15 minutes'], [3600, 'Every hour']] as const
const lasted = (s: number) => (s < 60 ? 'under a minute' : span(s))
const State = ({ c }: { c: SiteCheck }) => c.paused ? <Tone level="">Paused</Tone> : !c.lastAt ? <Tone level="run">Not looked yet</Tone> : c.down ? <Tone level="er">Down for {lasted(Date.now() / 1000 - c.downSince)}</Tone> : c.error ? <Tone level="wa">Looking again</Tone> : <Tone level="ok">Up</Tone>

export function UptimePage() {
  const admin = useAdmin()
  const { data, error, reload } = useData<SiteCheck[]>('/checks', ['check'])
  const [form, setForm] = useState(false)
  return (
    <>
      <h1>Uptime</h1>
      <Panel title="Sites the panel looks at" side={admin && <button className="btn sm" onClick={() => setForm(true)}><Icon name="plus" size={13} />Site</button>}>
        {!data ? <Loading error={error} retry={reload} /> : !data.length ? <div className="empty">The panel can open your sites now and then, as a visitor would, and tell you when one stops answering.</div> : (
          <div className="scroll"><table style={{ minWidth: 640 }}><thead><tr><th>Site</th><th>State</th><th>Answers in</th><th>Up, 24 hours</th><th>Up, 30 days</th><th>Last look</th></tr></thead><tbody>
            {data.map((c) => (
              <tr key={c.id}>
                <td><Link href={`/uptime/${c.id}`}><b className="wrap">{c.url.replace(/^https:\/\/(.*?)\/?$/, '$1')}</b></Link></td>
                <td style={{ maxWidth: 320 }}><State c={c} />{c.error && !c.paused && <div className="mu sm wrap">{c.error}</div>}</td>
                <td className="mono">{c.lastAt && !c.error ? `${c.ms} ms` : ''}</td><td className="mono">{up(c.day)}</td><td className="mono">{up(c.month)}</td><td className="mu sm">{ago(c.lastAt)}</td>
              </tr>
            ))}
          </tbody></table></div>
        )}
      </Panel>
      <p className="mu sm">The panel looks from its own server, so if that one is off, nobody looks. Alerts go where Settings says. Only addresses on the public internet can be checked.</p>
      {form && <CheckForm have={data ?? []} onClose={() => setForm(false)} onDone={() => { setForm(false); reload(); setTimeout(reload, 7000) }} />}
    </>
  )
}

function CheckForm({ old, have = [], onClose, onDone }: { old?: SiteCheck; have?: SiteCheck[]; onClose: () => void; onDone: () => void }) {
  const { data: domains } = useData<{ domains: Domain[]; platform: { host: string }[] }>(old ? null : '/domains')
  const [f, set] = useState({ url: '', every: old?.every ?? 300, want: old?.want ?? '', paused: old?.paused ?? false })
  const [picked, setPicked] = useState<string[]>([])
  const act = useAction()
  const rest = domains ? [...domains.domains.map((d) => d.host), ...domains.platform.map((d) => d.host)].filter((h) => !h.startsWith('*') && !have.some((c) => c.host === h)) : []
  return (
    <Modal title={old ? old.url : 'Check a site'} onClose={onClose}>
      <form className="col" onSubmit={(e) => {
        e.preventDefault()
        act.run(async () => {
          const urls = [...(f.url.trim() ? [f.url.trim()] : []), ...picked.map((h) => `https://${h}`)]
          await (old ? api('PUT', `/checks/${old.id}`, f) : post('/checks', { ...f, urls }))
          onDone()
        })
      }}>
        {!old && <Field label="Address"><input className="inp mono" autoFocus required={!picked.length} spellCheck={false} value={f.url} onChange={(e) => set({ ...f, url: e.target.value })} placeholder="https://example.com" /></Field>}
        {!old && rest.length > 0 && <fieldset className="col" style={{ gap: 6 }}><div className="row between sm"><b>Or pick from your domains</b><button type="button" className="link" onClick={() => setPicked(picked.length === rest.length ? [] : rest)}>{picked.length === rest.length ? 'None' : 'All'}</button></div>
          <div className="picks">{rest.map((h) => <Check key={h} on={picked.includes(h)} set={(v) => setPicked(v ? [...picked, h] : picked.filter((x) => x !== h))}>{h}</Check>)}</div></fieldset>}
        <Field label="How often"><select className="inp" value={f.every} onChange={(e) => set({ ...f, every: +e.target.value })}>{EVERY.map(([n, l]) => <option key={n} value={n}>{l}</option>)}</select></Field>
        <Field label="Text that must be in the page" hint="Optional. Catches a site that answers with an empty or wrong page."><input className="inp" maxLength={200} value={f.want} onChange={(e) => set({ ...f, want: e.target.value })} /></Field>
        {old && <Check on={f.paused} set={(paused) => set({ ...f, paused })}>Pause this check</Check>}
        <Err text={act.error} />
        <div><button className="btn pri" disabled={act.busy}>{old ? 'Save' : picked.length > 1 ? `Check ${picked.length + (f.url.trim() ? 1 : 0)} sites` : 'Check it'}</button></div>
      </form>
    </Modal>
  )
}

export function UptimeSite({ id }: { id: number }) {
  const admin = useAdmin()
  const { destroy } = useShell()
  const { data, error, reload } = useData<{ check: SiteCheck; hours: Spell[]; days: Spell[]; outages: { since: number; until: number; error: string }[] }>(`/checks/${id}`, ['check'])
  const [edit, setEdit] = useState(false)
  if (!data) return <Loading error={error} retry={reload} />
  const c = data.check, h = data.hours, now = Math.floor(Date.now() / 1000)
  const day = (n: number) => { const t = now - (now % 86400) - (89 - n) * 86400; return { t, d: data.days.find((x) => x.at === t) } }
  const word = (d?: Spell) => (!d ? 'no data' : d.bad ? `${up(d)} up` : 'up all day')
  const outageTime = (o: { since: number; until: number }) => lasted((o.until || now) - o.since)
  return (
    <>
      <div className="row between">
        <div className="col tight"><Link href="/uptime" className="sm">← Uptime</Link><h1>{c.host}</h1><a className="mono wrap" href={c.url} target="_blank" rel="noreferrer">{c.url}</a></div>
        {admin && <div className="row"><button className="btn" onClick={() => setEdit(true)}>Edit</button><button className="btn dan" onClick={() => destroy('check.remove', String(id), () => { location.href = '/uptime' })}>Delete…</button></div>}
      </div>
      {c.error && !c.paused && <div className={`note ${c.down ? 'er' : 'wa'}`}>{c.error}{!c.down && ' The panel looks again in half a minute before it calls the site down.'}</div>}
      <div className="cards">
        <div className="pn stat">Now<b style={{ fontSize: 16 }}><State c={c} /></b>{EVERY.find((e) => e[0] === c.every)?.[1]}, last {ago(c.lastAt)}</div>
        <div className="pn stat">Up, 24 hours<b>{up(c.day)}</b></div>
        <div className="pn stat">Up, 30 days<b>{up(c.month)}</b></div>
        <div className="pn stat">Certificate<b style={{ fontSize: 16 }}>{c.certUntil ? `${Math.max(0, Math.floor((c.certUntil - now) / 86400))} days left` : 'None'}</b>{c.certUntil > 0 && `Until ${new Date(c.certUntil * 1000).toLocaleDateString()}`}</div>
      </div>
      <Panel title="The last 90 days">
        <div className="pad col" style={{ gap: 8 }}>
          <div className="days">{Array.from({ length: 90 }, (_, i) => { const { t, d } = day(i); const l = `${new Date(t * 1000).toLocaleDateString()}: ${word(d)}`; return <i key={t} className={!d ? '' : d.bad ? (d.bad / d.n > 0.05 ? 'er' : 'wa') : 'ok'} title={l} aria-label={l} role="img" /> })}</div>
          <div className="row between mu sm"><span>90 days ago</span><span className="row"><i className="dot ok" />Up<i className="dot wa" />Down for a moment<i className="dot er" />Down more than 5%</span><span>Today</span></div>
        </div>
      </Panel>
      <Panel title="How fast it answers, 7 days">
        {h.length ? <div className="charts one"><TimeChart title="Time to answer" at={h.map((s) => s.at)} step={3600} from={now - 7 * 86400} to={now} max={roundUp(Math.max(...h.map((s) => s.max)))} show={(n) => (n >= 1000 ? `${n / 1000} s` : `${Math.round(n)} ms`)}
          lines={[{ name: 'Slowest', color: 'var(--c1b)', fill: true, values: h.map((s) => (s.n > s.bad ? s.max : null)) }, { name: 'Average', color: 'var(--c1)', values: h.map((s) => (s.n > s.bad ? s.ms : null)) }]} /></div> : <div className="empty">Nothing yet.</div>}
      </Panel>
      <Panel title="Outages">
        {!data.outages.length ? <div className="empty">None so far.</div> : <div className="scroll"><table><thead><tr><th>From</th><th>Lasted</th><th>What happened</th></tr></thead><tbody>{data.outages.map((o) => <tr key={o.since}><td style={{ whiteSpace: 'nowrap' }}>{when(o.since)}</td><td style={{ whiteSpace: 'nowrap' }}>{o.until ? outageTime(o) : <Tone level="er">{outageTime(o)}, still down</Tone>}</td><td className="wrap">{o.error}</td></tr>)}</tbody></table></div>}
      </Panel>
      {edit && <CheckForm old={c} onClose={() => setEdit(false)} onDone={() => { setEdit(false); reload(); setTimeout(reload, 7000) }} />}
    </>
  )
}
