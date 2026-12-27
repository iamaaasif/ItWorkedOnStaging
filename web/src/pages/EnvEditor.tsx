import { useEffect, useRef, useState } from 'react'
import { ago, api, ApiError, get, post, useData, type Env, type Job } from '../api'
import { Err, Field, Loading, Modal, Panel, revealWithCode, useAction, useAdmin, useShell } from '../ui'
import { EnvBackup } from './EnvBackup'

interface Var { key: string; value: string; secret: boolean; shared: boolean; by: string; updated: number }
interface Row { id: number; key: string; value: string; secret: boolean; was: Var | null; touched: boolean; gone: boolean }
export interface Scope { product: number; app: number; env: Env }

const secretish = /SECRET|TOKEN|PASSW|PRIVATE|CREDENTIAL|API_?KEY|ACCESS_KEY|DATABASE_URL|REDIS_URL|MONGO|DSN|_KEY$/i
let nextId = 1

/** Reads .env text: comments, export, quotes and quoted multi-line values. */
export function parseEnv(text: string) {
  const out = new Map<string, string>()
  const re = /^[ \t]*(?:export[ \t]+)?([A-Za-z_]\w*)[ \t]*=[ \t]*(?:"((?:\\[\s\S]|[^"\\])*)"|'([^']*)'|([^\r\n]*?))[ \t]*(?:#[^\r\n]*)?$/gm
  for (const m of text.matchAll(re)) {
    const v = m[2] !== undefined ? m[2].replace(/\\([\s\S])/g, (_, c) => (c === 'n' ? '\n' : c === 'r' ? '\r' : c === 't' ? '\t' : c)) : m[3] ?? m[4] ?? ''
    out.set(m[1], v)
  }
  return out
}

export function EnvEditor({ title, hint, scope, hasLive }: { title: string; hint: string; scope: Scope; hasLive?: boolean }) {
  const { toast, watch } = useShell()
  const admin = useAdmin()
  const q = `product=${scope.product}&app=${scope.app}&env=${scope.env}`
  const { data, error, reload } = useData<{ vars: Var[]; shared: Var[] }>(`/env?${q}`)
  const [rows, setRows] = useState<Row[]>([])
  const [shown, setShown] = useState<Record<string, string> | null>(null)
  const [open, setOpen] = useState<'' | 'code' | 'import' | 'history' | 'backup'>('')
  const [apply, setApply] = useState(true)
  const act = useAction()
  const hide = useRef(0)
  useEffect(() => { if (data) setRows(data.vars.map((v) => ({ id: nextId++, key: v.key, value: v.value, secret: v.secret, was: v, touched: false, gone: false }))) }, [data])
  useEffect(() => () => clearTimeout(hide.current), [])

  const reveal = async (code: string) => {
    setShown(await revealWithCode(`/env/reveal?${q}`, code))
    clearTimeout(hide.current)
    hide.current = window.setTimeout(() => setShown(null), 5 * 60000)
    setOpen('')
  }
  const patch = (id: number, p: Partial<Row>) => setRows((r) => r.map((x) => (x.id === id ? { ...x, ...p } : x)))
  const changed = rows.filter((r) => (r.gone ? !!r.was : r.was ? r.touched && (r.secret || r.was.secret || r.value !== r.was.value || r.secret !== r.was.secret) : r.key !== ''))
  const save = () => act.run(async () => {
    const live = rows.filter((r) => !r.gone && r.key)
    const dup = live.find((r, i) => live.findIndex((x) => x.key === r.key) !== i)
    if (dup) throw new Error(`${dup.key} is in the list twice.`)
    const r = await api<{ jobs: Job[] }>('PUT', '/env', {
      ...scope, apply,
      set: changed.filter((x) => !x.gone).map(({ key, value, secret }) => ({ key, value, secret })),
      unset: changed.filter((x) => x.gone).map((x) => x.key),
    })
    setShown(null)
    toast(r.jobs.length ? 'Saved. Restarting without downtime.' : 'Saved.')
    if (r.jobs.length === 1) watch(r.jobs[0].id)
    reload()
  })
  const bring = (text: string) => {
    const vars = parseEnv(text)
    setRows((old) => {
      const next = [...old]
      for (const [key, value] of vars) {
        const i = next.findIndex((r) => r.key === key)
        if (i >= 0) next[i] = { ...next[i], value, touched: true, gone: false }
        else next.push({ id: nextId++, key, value, secret: secretish.test(key), was: null, touched: true, gone: false })
      }
      return next
    })
    setOpen('')
    toast(vars.size ? `${vars.size} read. Check them, then save.` : 'No variables found in that text.', !vars.size)
  }
  const own = new Set(rows.filter((r) => !r.gone).map((r) => r.key))
  return (
    <Panel title={title} side={admin && <>
      <button className="btn sm" onClick={() => setOpen('history')}>History</button>
      <button className="btn sm" onClick={() => setOpen('import')}>Import .env</button>
      <button className="btn sm" onClick={() => setOpen('backup')}>Back up</button>
      {rows.some((r) => r.was?.secret) && <button className="btn sm" onClick={() => {
        if (shown) return setShown(null)
        reveal('').catch((e) => (e instanceof ApiError && e.status === 403 ? setOpen('code') : toast(e.message, true)))
      }}>{shown ? 'Hide secrets' : 'Reveal secrets'}</button>}
    </>}>
      {!data ? <Loading error={error} retry={reload} /> : <>
        <p className="mu sm pad" style={{ paddingBottom: 4 }}>{hint} Secrets are encrypted, and hidden after saving.</p>
        <div className="scroll"><table className="env">
          <thead><tr><th style={{ width: '30%' }}>Name</th><th>Value</th><th style={{ width: 90 }}>Secret</th><th style={{ width: 90 }} /></tr></thead>
          <tbody>
            {data.shared.filter((v) => !own.has(v.key)).map((v) => (
              <tr key={'s' + v.key}><td className="mono wrap">{v.key}</td><td className="mono mu wrap pre">{v.secret ? '••••••••••••' : v.value}</td><td className="mu sm">{v.secret ? 'Yes' : ''}</td><td><span className="chip">Shared</span></td></tr>
            ))}
            {rows.map((r) => {
              const locked = !!r.was?.secret && !r.touched
              return (
                <tr key={r.id} style={r.gone ? { opacity: 0.5 } : undefined}>
                  <td>{r.was ? <span className="mono wrap" style={r.gone ? { textDecoration: 'line-through' } : undefined}>{r.key}</span>
                    : <input className="inp mono" aria-label="Name" placeholder="NAME" value={r.key} spellCheck={false} onChange={(e) => { const key = e.target.value.trim(); patch(r.id, { key, secret: r.touched ? r.secret : secretish.test(key) }) }} />}</td>
                  <td><textarea className="inp value" rows={Math.min(8, (locked ? shown?.[r.key] ?? '' : r.value).split('\n').length)} aria-label={`Value of ${r.key || 'the new variable'}`} spellCheck={false} autoComplete="off" disabled={r.gone || !admin}
                    value={locked ? shown?.[r.key] ?? '' : r.value} placeholder={locked ? '•••••••••••• (type to replace)' : ''}
                    onChange={(e) => patch(r.id, { value: e.target.value, touched: true })} /></td>
                  <td><input type="checkbox" aria-label={`${r.key || 'New variable'} is a secret`} checked={r.secret} disabled={locked || r.gone || !admin} onChange={(e) => patch(r.id, { secret: e.target.checked, touched: true })} /></td>
                  <td className="end"><button className="btn sm" disabled={!admin} onClick={() => (r.was ? patch(r.id, { gone: !r.gone }) : setRows((x) => x.filter((y) => y.id !== r.id)))}>{r.gone ? 'Keep' : 'Remove'}</button></td>
                </tr>
              )
            })}
            {!rows.length && !data.shared.length && <tr><td colSpan={4} className="mu">Nothing set yet.</td></tr>}
          </tbody>
        </table></div>
        {admin && <div className="pad col" style={{ borderTop: '1px solid var(--bd)' }}>
          <Err text={act.error} />
          <div className="row between">
            <button className="btn" onClick={() => setRows([...rows, { id: nextId++, key: '', value: '', secret: false, was: null, touched: false, gone: false }])}>Add variable</button>
            <div className="row">
              {(hasLive ?? true) && <label className="check"><input type="checkbox" checked={apply} onChange={(e) => setApply(e.target.checked)} />Restart now, without downtime</label>}
              <button className="btn pri" disabled={act.busy || !changed.length} onClick={save}>{changed.length ? `Save ${changed.length} ${changed.length === 1 ? 'change' : 'changes'}` : 'Save'}</button>
            </div>
          </div>
        </div>}
      </>}
      {open === 'backup' && <EnvBackup place={scope} onClose={() => setOpen('')} onDone={reload} />}
      {open === 'code' && <Code onClose={() => setOpen('')} submit={reveal} />}
      {open === 'import' && <Import onClose={() => setOpen('')} submit={bring} />}
      {open === 'history' && <History q={q} apply={apply} onClose={() => setOpen('')} onDone={() => { setOpen(''); reload() }} />}
    </Panel>
  )
}

function Code({ onClose, submit }: { onClose: () => void; submit: (code: string) => Promise<void> }) {
  const [code, set] = useState('')
  const act = useAction()
  return (
    <Modal title="Show secrets" onClose={onClose}>
      <form className="col" onSubmit={(e) => { e.preventDefault(); act.run(() => submit(code)) }}>
        <Field label="2FA code" hint="Secrets stay visible for 5 minutes. This is written to the audit log."><input className="inp mono" inputMode="numeric" autoComplete="one-time-code" placeholder="6 digits" autoFocus value={code} onChange={(e) => set(e.target.value)} /></Field>
        <Err text={act.error} />
        <div><button className="btn pri" disabled={act.busy || code.length < 6}>Show</button></div>
      </form>
    </Modal>
  )
}

function Import({ onClose, submit }: { onClose: () => void; submit: (t: string) => void }) {
  const [t, set] = useState('')
  return (
    <Modal title="Import .env" onClose={onClose}>
      <Field label="Paste the file" hint="Existing names are replaced. Nothing is saved until you check the list and press Save."><textarea className="inp" rows={12} spellCheck={false} autoFocus value={t} onChange={(e) => set(e.target.value)} /></Field>
      <div><button className="btn pri" disabled={!t.trim()} onClick={() => submit(t)}>Read it</button></div>
    </Modal>
  )
}

function History({ q, apply, onClose, onDone }: { q: string; apply: boolean; onClose: () => void; onDone: () => void }) {
  const { toast, watch } = useShell()
  const [list, setList] = useState<{ id: number; at: number; by: string; changes: string }[] | null>(null)
  const act = useAction()
  useEffect(() => { act.run(async () => setList(await get(`/env/history?${q}`))) }, [q])
  return (
    <Modal title="Env var history" onClose={onClose} wide>
      <Err text={act.error} />
      {list && !list.length && <span className="mu">No changes yet.</span>}
      {list?.map((h) => (
        <div key={h.id} className="row between" style={{ flexWrap: 'nowrap' }}>
          <span className="wrap"><b>{h.by}</b> {h.changes}<span className="mu sm"> · {ago(h.at)}</span></span>
          <button className="btn sm" disabled={act.busy} onClick={() => act.run(async () => {
            const r = await post<{ jobs: Job[] }>('/env/rollback', { id: h.id, apply })
            toast('Put back to how it was before that change.')
            if (r.jobs.length === 1) watch(r.jobs[0].id)
            onDone()
          })}>Undo back to here</button>
        </div>
      ))}
    </Modal>
  )
}
