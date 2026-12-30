import { createContext, useCallback, useContext, useEffect, useId, useRef, useState, type AnchorHTMLAttributes, type ReactNode } from 'react'
import { api, get, go, post, span, type Job, type JobLine, type User } from './api'

const paths: Record<string, string> = {
  overview: 'M3 3h7v7H3zM14 3h7v7h-7zM3 14h7v7H3zM14 14h7v7h-7z',
  products: 'M21 8l-9-5-9 5 9 5 9-5zM3 8v8l9 5 9-5V8M12 13v8',
  servers: 'M4.5 4h15A1.5 1.5 0 0 1 21 5.5v4a1.5 1.5 0 0 1-1.5 1.5h-15A1.5 1.5 0 0 1 3 9.5v-4A1.5 1.5 0 0 1 4.5 4zM4.5 13h15a1.5 1.5 0 0 1 1.5 1.5v4a1.5 1.5 0 0 1-1.5 1.5h-15A1.5 1.5 0 0 1 3 18.5v-4A1.5 1.5 0 0 1 4.5 13zM7 7.5h.01M7 16.5h.01',
  apps: 'M8 8l-4 4 4 4M16 8l4 4-4 4M14 5l-4 14',
  cloud: 'M7 18a4.5 4.5 0 0 1-.5-9 6 6 0 0 1 11.6 1.5A3.8 3.8 0 0 1 17.5 18z',
  activity: 'M3 12h4l3-8 4 16 3-8h4',
  pulse: 'M12 20C6 15.500 3 12.500 3 8.800A4.300 4.300 0 0 1 12 7a4.300 4.300 0 0 1 9 1.800c0 3.700-3 6.700-9 11.200zM7 12h2.500l1.500-3 2 5 1.500-2H17',
  settings: 'M4 7h10M18 7h2M4 17h2M10 17h10M16 5v4M8 15v4',
  search: 'M18 11a7 7 0 1 1-14 0 7 7 0 0 1 14 0zM20 20l-4-4',
  plus: 'M12 5v14M5 12h14', close: 'M6 6l12 12M18 6L6 18', play: 'M7 5l12 7-12 7V5z', menu: 'M4 7h16M4 12h16M4 17h16',
  moon: 'M20 14.5A8 8 0 1 1 9.5 4 6.5 6.5 0 0 0 20 14.5z', warn: 'M12 3l10 18H2L12 3zM12 10v5M12 18h.01', check: 'M5 12.5l4.5 4.500L19 7.5',
  shield: 'M12 3l8 3v6c0 4.5-3.4 8-8 9-4.6-1-8-4.5-8-9V6l8-3z', lock: 'M6.5 10h11a1.5 1.5 0 0 1 1.5 1.500v7a1.5 1.5 0 0 1-1.5 1.500h-11A1.5 1.5 0 0 1 5 18.500v-7A1.5 1.5 0 0 1 6.5 10zM8 10V7a4 4 0 0 1 8 0v3',
  globe: 'M21 12a9 9 0 1 1-18 0 9 9 0 0 1 18 0zM3 12h18M12 3c5 5 5 13 0 18M12 3c-5 5-5 13 0 18',
  archive: 'M3 4h18v5H3zM5 9v11h14V9M10 13h4',
  mail: 'M4 5h16a1 1 0 0 1 1 1v12a1 1 0 0 1-1 1H4a1 1 0 0 1-1-1V6a1 1 0 0 1 1-1zM3.5 6.5L12 13l8.5-6.5',
  folder: 'M3 6.500A1.5 1.5 0 0 1 4.5 5H9l2 2.500h8.500A1.5 1.5 0 0 1 21 9v9.500a1.5 1.5 0 0 1-1.5 1.500h-15A1.5 1.5 0 0 1 3 18.500z',
  file: 'M6 3h8l4 4v14H6zM14 3v4h4',
}
export function Icon({ name, size = 16 }: { name: string; size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true" style={{ flex: 'none' }}>
      <path d={paths[name]} />
    </svg>
  )
}

export function Link({ href, onClick, ...rest }: AnchorHTMLAttributes<HTMLAnchorElement> & { href: string }) {
  return (
    <a href={href} {...rest} onClick={(e) => {
      onClick?.(e)
      if (e.defaultPrevented || e.metaKey || e.ctrlKey || e.shiftKey || e.button !== 0) return
      e.preventDefault()
      go(href)
    }} />
  )
}

export function Panel({ title, side, children }: { title: ReactNode; side?: ReactNode; children: ReactNode }) {
  return (
    <section className="pn">
      <header><h2>{title}</h2><div className="row">{side}</div></header>
      {children}
    </section>
  )
}

export function Tone({ level, children }: { level: 'ok' | 'wa' | 'er' | 'run' | ''; children: ReactNode }) {
  return <span className="row" style={{ gap: 7, flexWrap: 'nowrap' }}><span className={`dot ${level}`} />{children}</span>
}

export function Meter({ value, warn = 80, bad = 90 }: { value: number; warn?: number; bad?: number }) {
  return (
    <div className="col tight" style={{ minWidth: 70 }}>
      <span className="mono">{value}%</span>
      <div className="bar"><i className={value >= bad ? 'er' : value >= warn ? 'wa' : ''} style={{ width: `${Math.min(100, value)}%` }} /></div>
    </div>
  )
}

export function Loading({ error, retry }: { error: string; retry?: () => void }) {
  return error
    ? <div className="empty"><span>{error}</span>{retry && <button className="btn" onClick={retry}>Try again</button>}</div>
    : <div className="empty" role="status">Loading…</div>
}

export function Field({ label, hint, children }: { label: string; hint?: ReactNode; children: ReactNode }) {
  return <label>{label}{children}{hint && <small>{hint}</small>}</label>
}

export const Check = ({ on, set, children, disabled }: { on: boolean; set: (v: boolean) => void; children: ReactNode; disabled?: boolean }) =>
  <label className="check"><input type="checkbox" checked={on} disabled={disabled} onChange={(e) => set(e.target.checked)} /><span>{children}</span></label>

export const Code2FA = ({ value, set }: { value: string; set: (v: string) => void }) =>
  <Field label="2FA code"><input className="inp mono" style={{ maxWidth: 160 }} value={value} onChange={(e) => set(e.target.value)} inputMode="numeric" autoComplete="one-time-code" placeholder="6 digits" required /></Field>

export function Modal({ title, onClose, wide, children }: { title: string; onClose: () => void; wide?: boolean; children: ReactNode }) {
  const ref = useRef<HTMLDivElement>(null)
  const id = useId()
  const close = useRef(onClose)
  close.current = onClose
  useEffect(() => {
    const back = document.activeElement as HTMLElement | null
    const box = ref.current!
    if (!box.contains(document.activeElement)) box.focus()
    const key = (e: KeyboardEvent) => {
      if (e.key === 'Escape') { e.stopPropagation(); close.current() }
      if (e.key !== 'Tab') return
      const f = [...box.querySelectorAll<HTMLElement>('a[href],button:not(:disabled),input:not(:disabled),select,textarea')]
      if (!f.length) return
      const i = f.indexOf(document.activeElement as HTMLElement)
      if (e.shiftKey && i <= 0) { e.preventDefault(); f.at(-1)!.focus() }
      else if (!e.shiftKey && i === f.length - 1) { e.preventDefault(); f[0].focus() }
    }
    box.addEventListener('keydown', key)
    document.body.style.overflow = 'hidden'
    return () => { box.removeEventListener('keydown', key); document.body.style.overflow = ''; back?.focus() }
  }, [])
  return (
    <div className="veil" onMouseDown={(e) => { if (e.target === e.currentTarget) onClose() }}>
      <div className={`pn modal ${wide ? 'wide' : ''}`} role="dialog" aria-modal="true" aria-labelledby={id} tabIndex={-1} ref={ref}>
        <header><h2 id={id}>{title}</h2><button className="btn bare sm" onClick={onClose} aria-label="Close"><Icon name="close" size={14} /></button></header>
        <div className="pad col">{children}</div>
      </div>
    </div>
  )
}

/** Runs an async action with a busy flag and an error line. */
/** What the server allows is decided there; this only hides what can't work. */
export const useAdmin = () => { const r = useShell().user.role; return r === 'owner' || r === 'admin' }

export function useAction() {
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const run = useCallback(async (fn: () => Promise<unknown>) => {
    setBusy(true); setError('')
    try { await fn() } catch (e) { setError((e as Error).message) } finally { setBusy(false) }
  }, [])
  return { busy, error, run, setError }
}
export const Err = ({ text }: { text: string }) => (text ? <div className="note er" role="alert">{text}</div> : null)

// --- things any page can open

interface Shell {
  user: User
  toast: (msg: string, bad?: boolean) => void
  /** Does something and reports failure as a toast. */
  attempt: (fn: () => Promise<unknown>, done?: string) => Promise<boolean>
  watch: (job: number) => void
  destroy: (kind: string, target: string, done?: () => void) => void
}
const Ctx = createContext<Shell>(null!)
export const useShell = () => useContext(Ctx)

export function ShellProvider({ user, children }: { user: User; children: ReactNode }) {
  const [toasts, setToasts] = useState<{ id: number; msg: string; bad: boolean }[]>([])
  const [job, setJob] = useState<number | null>(null)
  const [danger, setDanger] = useState<{ kind: string; target: string; done?: () => void } | null>(null)
  const toast = useCallback((msg: string, bad = false) => {
    const id = Date.now() + Math.random()
    setToasts((t) => [...t.slice(-3), { id, msg, bad }])
    setTimeout(() => setToasts((t) => t.filter((x) => x.id !== id)), bad ? 9000 : 4000)
  }, [])
  const attempt = useCallback(async (fn: () => Promise<unknown>, done?: string) => {
    try { await fn(); if (done) toast(done); return true } catch (e) { toast((e as Error).message, true); return false }
  }, [toast])
  const destroy = useCallback((kind: string, target: string, done?: () => void) => setDanger({ kind, target, done }), [])
  return (
    <Ctx.Provider value={{ user, toast, attempt, watch: setJob, destroy }}>
      {children}
      {danger && <Confirm {...danger} onClose={() => setDanger(null)} />}
      {job !== null && <JobModal key={job} id={job} onClose={() => setJob(null)} />}
      <div className="toast" role="status" aria-live="polite">{toasts.map((t) => <div key={t.id} className={t.bad ? 'er' : ''}>{t.msg}</div>)}</div>
    </Ctx.Provider>
  )
}

// --- the two-step confirmation every destructive action uses

interface PreviewT { title: string; goes: string[] | null; notes: string[] | null; type: string; twoFA: boolean; verb: string; block: string }

function Confirm({ kind, target, done, onClose }: { kind: string; target: string; done?: () => void; onClose: () => void }) {
  const { toast, watch } = useShell()
  const [pv, setPv] = useState<PreviewT | null>(null)
  const [token, setToken] = useState('')
  const [step, setStep] = useState(1)
  const [typed, setTyped] = useState('')
  const [code, setCode] = useState('')
  const act = useAction()
  const load = useCallback(() => act.run(async () => {
    const r = await post<{ preview: PreviewT; token: string }>('/confirm', { kind, target })
    setPv(r.preview); setToken(r.token); setStep(1); setTyped(''); setCode('')
  }), [kind, target])
  useEffect(() => { load() }, [load])

  const run = () => act.run(async () => {
    const r = await post<{ job: Job | null }>('/confirm/run', { token, typed, code })
    onClose(); done?.()
    if (r.job) watch(r.job.id); else toast('Done.')
  })
  return (
    <Modal title={pv?.title ?? 'Checking what this affects'} onClose={onClose}>
      {!pv ? <Loading error={act.error} retry={load} /> : pv.block ? (
        <>
          <div className="note wa">{pv.block}</div>
          <div className="row"><button className="btn" onClick={onClose}>Close</button></div>
        </>
      ) : (
        <>
          <div className="steps" role="img" aria-label={`Step ${step} of 2`}><i className="on" /><i className={step > 1 ? 'on' : ''} /></div>
          {step === 1 ? (
            <>
              <div className="col tight"><b>What goes</b><ul style={{ margin: 0, paddingLeft: 18 }}>{pv.goes?.map((g) => <li key={g} className="wrap">{g}</li>)}</ul></div>
              {pv.notes && <div className="note col tight">{pv.notes.map((n) => <span key={n}>{n}</span>)}</div>}
              <div className="row between"><button className="btn" onClick={onClose}>Cancel</button><button className="btn dan" onClick={() => setStep(2)}>Continue</button></div>
            </>
          ) : (
            <form className="col" onSubmit={(e) => { e.preventDefault(); run() }}>
              <label><span>Type <span className="mono">{pv.type}</span> to confirm</span><input className="inp mono" value={typed} onChange={(e) => setTyped(e.target.value)} autoFocus autoComplete="off" spellCheck={false} /></label>
              {pv.twoFA && <Field label="2FA code"><input className="inp mono" value={code} onChange={(e) => setCode(e.target.value)} inputMode="numeric" autoComplete="one-time-code" placeholder="6 digits" /></Field>}
              <Err text={act.error} />
              <div className="row between">
                <button type="button" className="btn" onClick={load}>Start again</button>
                <button className="btn dan" disabled={act.busy || typed !== pv.type || (pv.twoFA && code.replace(/\s/g, '').length !== 6)}>{pv.verb}</button>
              </div>
            </form>
          )}
        </>
      )}
    </Modal>
  )
}

// --- watching a job

export const jobTone = (s: string) => (s === 'running' ? 'run' : s === 'ok' ? 'ok' : s === 'cancelled' ? 'wa' : 'er') as 'run' | 'ok' | 'wa' | 'er'

function JobModal({ id, onClose }: { id: number; onClose: () => void }) {
  const { attempt } = useShell()
  const [job, setJob] = useState<Job | null>(null)
  const [lines, setLines] = useState<JobLine[]>([])
  const [error, setError] = useState('')
  const box = useRef<HTMLDivElement>(null)
  const stick = useRef(true)
  useEffect(() => {
    const es = new EventSource(`/api/jobs/${id}/stream`)
    const on = (t: string, f: (d: any) => void) => es.addEventListener(t, (e) => f(JSON.parse((e as MessageEvent).data)))
    on('start', (d) => { setJob(d.job); setLines(d.lines); setError('') })
    on('line', (l: JobLine) => setLines((p) => (p.length && p.at(-1)!.seq >= l.seq ? p : [...p, l])))
    on('end', (j) => { setJob(j); es.close() })
    es.onerror = () => { if (es.readyState === EventSource.CLOSED) setError("This job's output couldn't be loaded.") }
    return () => es.close()
  }, [id])
  useEffect(() => { if (stick.current && box.current) box.current.scrollTop = box.current.scrollHeight }, [lines, job])
  const steps = new Map<string, JobLine | null>()
  for (const l of lines) if (l.done) steps.set(l.step, l); else if (!steps.has(l.step)) steps.set(l.step, null)
  return (
    <Modal title={job?.title ?? 'Job'} onClose={onClose} wide>
      {error && <Err text={error} />}
      {job && (
        <div className="row between">
          <div className="row">
            <Tone level={jobTone(job.status)}><b>{{ running: 'Running', ok: 'Done', failed: 'Failed', cancelled: 'Cancelled', interrupted: 'Interrupted' }[job.status] ?? job.status}</b></Tone>
            {job.finished > 0 && <span className="mu sm">in {job.finished - job.started < 60 ? `${job.finished - job.started} s` : span(job.finished - job.started)}</span>}
          </div>
          {job.status === 'running' && <button className="btn sm" onClick={() => attempt(() => api('POST', `/jobs/${id}/cancel`, {}))}>Cancel</button>}
        </div>
      )}
      <div className="row">
        {[...steps].map(([name, d]) => (
          <span key={name} className={`chip ${d ? 'ok' : job && job.status !== 'running' ? 'er' : ''}`}>
            {!d && job?.status === 'running' && <span className="dot run" />}{name}{d && ` · ${d.ms < 950 ? `${d.ms} ms` : `${(d.ms / 1000).toFixed(1)} s`}`}
          </span>
        ))}
      </div>
      {job?.error && <Err text={job.error} />}
      <div className="log" style={{ borderRadius: 8 }} ref={box} tabIndex={0} aria-label="Job output"
        onScroll={(e) => { const b = e.currentTarget; stick.current = b.scrollHeight - b.scrollTop - b.clientHeight < 40 }}>
        {lines.filter((l) => l.line).map((l) => <div key={l.seq}>{l.line}</div>)}
        {!lines.some((l) => l.line) && <span className="mu">No output yet</span>}
      </div>
    </Modal>
  )
}

export function Copy({ text }: { text: string }) {
  const [ok, set] = useState(false)
  const { toast } = useShell()
  return (
    <div className="cmd">
      <code>{text}</code>
      <button type="button" className="btn sm" onClick={async () => {
        try { await navigator.clipboard.writeText(text); set(true); setTimeout(() => set(false), 1500) } catch { toast('Copying was blocked. Select the text instead.', true) }
      }}>{ok ? 'Copied' : 'Copy'}</button>
    </div>
  )
}

/** A log that keeps up with a stream unless the reader scrolls up. */
export function LiveLog({ url }: { url: string }) {
  const [lines, setLines] = useState<string[]>([])
  const [state, setState] = useState('Connecting…')
  const [round, setRound] = useState(0)
  const box = useRef<HTMLDivElement>(null)
  const stick = useRef(true)
  useEffect(() => {
    setLines([]); setState('Connecting…')
    let buf: string[] = []
    const es = new EventSource(url)
    es.addEventListener('ready', () => { buf = []; setLines([]); setState('Live') })
    es.addEventListener('line', (e) => buf.push(JSON.parse((e as MessageEvent).data).line))
    es.addEventListener('end', (e) => { setState(JSON.parse((e as MessageEvent).data)); es.close() })
    es.onerror = () => setState(es.readyState === EventSource.CLOSED ? 'Disconnected' : 'Reconnecting…')
    const t = setInterval(() => {
      if (!buf.length) return
      const add = buf; buf = []
      setLines((p) => [...p, ...add].slice(-3000))
    }, 150)
    return () => { es.close(); clearInterval(t) }
  }, [url, round])
  useEffect(() => { if (stick.current && box.current) box.current.scrollTop = box.current.scrollHeight }, [lines])
  return (
    <>
      <div className="row between pad" style={{ paddingBlock: 10 }}>
        <Tone level={state === 'Live' ? 'ok' : 'wa'}><span className="sm">{state}</span></Tone>
        {state !== 'Live' && <button className="btn sm" onClick={() => setRound(round + 1)}>Reconnect</button>}
      </div>
      <div className="log" ref={box} tabIndex={0} aria-label="Live log" onScroll={(e) => { const b = e.currentTarget; stick.current = b.scrollHeight - b.scrollTop - b.clientHeight < 40 }}>
        {lines.map((l, i) => <div key={i}>{l}</div>)}
        {!lines.length && <span className="mu">Nothing logged yet</span>}
      </div>
    </>
  )
}

export async function revealWithCode(path: string, code: string) {
  if (code) await post('/elevate', { code })
  return get<Record<string, string>>(path)
}

/** Tags of a server or an app, with a small editor. */
export function Tags({ kind, id, tags, onSaved }: { kind: 'server' | 'app'; id: string | number; tags: string[]; onSaved: () => void }) {
  const [edit, setEdit] = useState<string | null>(null)
  const act = useAction()
  return (
    <>
      {tags.map((t) => <span key={t} className="chip">{t}</span>)}
      <button className="link sm" onClick={() => setEdit(tags.join(', '))}>{tags.length ? 'Edit tags' : 'Add tags'}</button>
      {edit !== null && <Modal title="Tags" onClose={() => setEdit(null)}><form className="col" onSubmit={(e) => { e.preventDefault(); act.run(async () => { await api('PUT', '/tags', { kind, ref: String(id), tags: edit.split(',') }); setEdit(null); onSaved() }) }}>
        <Field label="Tags, with commas between them"><input className="inp" autoFocus value={edit} onChange={(e) => setEdit(e.target.value)} placeholder="client, legacy, eu" /></Field><Err text={act.error} /><div><button className="btn pri" disabled={act.busy}>Save</button></div>
      </form></Modal>}
    </>
  )
}

/** A filter box and tag buttons above a list. */
export function useFilter<T extends { name: string; tags: string[] }>(list: T[], words: (x: T) => string) {
  const [q, setQ] = useState('')
  const [tag, setTag] = useState('')
  const all = [...new Set(list.flatMap((x) => x.tags))].sort()
  const on = all.includes(tag) ? tag : ''
  const shown = list.filter((x) => (!on || x.tags.includes(on)) && `${x.name} ${x.tags.join(' ')} ${words(x)}`.toLowerCase().includes(q.trim().toLowerCase()))
  const bar = list.length > 5 || all.length ? <div className="row"><input className="inp" style={{ width: 220 }} aria-label="Filter" placeholder="Filter" value={q} onChange={(e) => setQ(e.target.value)} />{all.map((t) => <button key={t} className={`chip ${on === t ? 'on' : ''}`} aria-pressed={on === t} onClick={() => setTag(on === t ? '' : t)}>{t}</button>)}</div> : null
  return { shown, bar }
}
