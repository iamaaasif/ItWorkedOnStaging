import { Suspense, lazy, useEffect, useState } from 'react'
import { api, bytes, get, post, useData, when, type AppDatabase, type Job, type OwnDB, type Point } from '../api'
import { Err, Field, Loading, Modal, Panel, useAction, useShell } from '../ui'
import { BackupsPage } from './Backups'

const Editor = lazy(() => import('./Editor'))

interface Table { name: string; view: boolean; rows: number; bytes: number }
interface Column { name: string; type: string; null: boolean; key: boolean; default: string }
interface Result { columns: string[] | null; rows: (string | null)[][] | null; more: boolean; schema?: Column[]; changed: number; ms: number }
const PAGE = 50

/** Parts of a MongoDB document come as JSON, unless they were too long. */
const pretty = (v: string) => { try { return /^[{[]/.test(v) ? JSON.stringify(JSON.parse(v), null, 2) : v } catch { return v } }

function Grid({ r, sort, onSort, mongo, onPick }: { r: Result; mongo?: boolean; onPick?: (id: string) => void; sort?: { by: string; desc: boolean }; onSort?: (by: string) => void }) {
  const [open, setOpen] = useState<number | null>(null)
  const cols = r.columns ?? [], rows = r.rows ?? [], none = mongo ? '' : 'NULL'
  useEffect(() => setOpen(null), [r])
  return (
    <>
      <div className="scroll" style={{ maxHeight: 520, overflow: 'auto' }} tabIndex={0} aria-label="Rows"><table className="grid"><thead><tr>{cols.map((c, i) => (
        <th key={i} aria-sort={sort?.by === c ? (sort.desc ? 'descending' : 'ascending') : undefined}>{onSort ? <button className="link" style={{ color: 'inherit' }} onClick={() => onSort(c)}>{c}{sort?.by === c && (sort.desc ? ' ↓' : ' ↑')}</button> : c}</th>
      ))}</tr></thead><tbody>{rows.map((row, i) => (
        <tr key={i} className={open === i ? 'sel' : ''} onClick={() => setOpen(open === i ? null : i)} style={{ cursor: 'pointer' }}>{row.map((v, j) => <td key={j} className="mono">{v === null ? <span className="mu">{none}</span> : v.length > 80 ? v.slice(0, 80) + '…' : v}</td>)}</tr>
      ))}</tbody></table></div>
      {!rows.length && <div className="empty">{mongo ? 'No documents.' : 'No rows.'}</div>}
      {open !== null && rows[open] && <div className="col tight pad" style={{ borderTop: '1px solid var(--bd)' }}>{onPick && rows[open][cols.indexOf('_id')] && <div><button className="btn sm" onClick={() => onPick(rows[open][cols.indexOf('_id')]!)}>Change this document…</button></div>}{cols.map((c, j) => mongo && rows[open][j] === null ? null : <div key={j} className="row" style={{ alignItems: 'baseline', flexWrap: 'nowrap' }}><b className="sm wrap" style={{ width: 150, flex: 'none' }}>{c}</b><span className="mono wrap pre">{mongo ? pretty(rows[open][j]!) : rows[open][j] ?? <span className="mu">NULL</span>}</span></div>)}</div>}
    </>
  )
}

/** What the browser looks into. With change set, it can change it too: that gives the kind and target of a confirmed action. */
interface Source { base: string; query: string; label: string; change?: (sql: string) => Promise<[kind: string, target: string]>; mongo?: MongoChange }
interface MongoChange { change?: (c: object) => Promise<[kind: string, target: string]> }

/** Looks into an app's database. Reading is free; changes go through the two steps. */
export const Browser = ({ db }: { db: AppDatabase }) => <Tables src={{ base: `/databases/${db.id}`, query: '', label: `${db.engine === 'pg' ? 'PostgreSQL' : 'MySQL'} as ${db.user}`, change: async (sql) => ['database.sql', `${db.id}:${sql}`] }} />

interface DBServer { container: string; service: string; engine: string; version: string; databases: { name: string; bytes: number }[]; problem: string; locked: boolean; login: string }

const engineName = (s: DBServer) => s.engine === 'pg' ? 'PostgreSQL' : s.engine === 'mongo' ? 'MongoDB' : /maria/i.test(s.version) ? 'MariaDB' : 'MySQL'

/** The databases that run on a server, in Docker or without: looking, changing, backing up. */
export function ServerDatabases({ base, server, watching, docker }: { base: string; server: string; watching: boolean; docker?: boolean }) {
  const { attempt } = useShell()
  const { data, error, reload } = useData<DBServer[]>(`${base}/db`)
  const [at, setAt] = useState('')
  const [login, setLogin] = useState<DBServer | null>(null)
  const [restore, setRestore] = useState<DBServer | null>(null)
  const [backups, setBackups] = useState<OwnDB | null>(null)
  if (!data) return <Panel title="Databases"><Loading error={error} retry={reload} /></Panel>
  const all = data.flatMap((s) => s.databases.map((d) => ({ key: `${s.container}/${d.name}`, s, d })))
  const on = all.find((x) => x.key === at) ?? all.find((x) => x.d.bytes > 0) ?? all[0]
  // Backups and changes go by a number, which a database gets the first time.
  const own = () => post<OwnDB>(`${base}/db/own`, { container: on.s.container, name: on.d.name })
  const mongo = on?.s.engine === 'mongo'
  return (
    <>
      <Panel title="Databases" side={<button className="btn sm" onClick={reload}>Refresh</button>}>
        {data.map((s) => <div className="line" key={s.container} style={{ alignItems: 'center', flexWrap: 'wrap' }}>
          <span className="grow wrap" style={{ minWidth: 200 }}><b>{s.service || s.container}</b><div className="mu sm">{engineName(s)} {s.version.split(/[ -]/)[0]}{s.login && <> · as {s.login} · <button className="link" onClick={() => attempt(() => api('DELETE', `${base}/db/login?container=${encodeURIComponent(s.container)}`), 'The panel forgot the login.').then(reload)}>Forget login</button></>}</div>{s.problem && <div className="sm">Can't be looked at: {s.problem}</div>}</span>
          <span className="row">{s.databases.map((d) => { const key = `${s.container}/${d.name}`; return <button key={key} className={`btn sm ${on?.key === key ? 'pri' : ''}`} aria-pressed={on?.key === key} onClick={() => { setAt(key); setBackups(null) }}>{d.name}{d.bytes > 0 && ` · ${bytes(d.bytes)}`}</button> })}
            {(s.locked || s.login) && <button className="btn sm" onClick={() => setLogin(s)}>{s.login ? 'Change login' : 'Enter login'}</button>}
            {!s.problem && !watching && <button className="btn sm" onClick={() => setRestore(s)}>Restore a backup…</button>}</span>
        </div>)}
        {!data.length && <div className="empty">{docker ? 'No PostgreSQL, MySQL, MariaDB or MongoDB container was found here.' : "No PostgreSQL, MySQL, MariaDB or MongoDB runs directly on this server. Databases in Docker are on the Docker tab."}</div>}
        {!!data.length && <p className="mu sm pad">{watching ? `Looking changes nothing on ${server}, so it works while the server is watch-only. Backups and changes need Allow changes on its page. ` : ''}A query is stopped after 10 seconds, and what you open is kept in the activity log.</p>}
      </Panel>
      {on && !watching && <div className="row"><button className={`btn sm ${backups ? '' : 'pri'}`} aria-pressed={!backups} onClick={() => setBackups(null)}>{mongo ? 'Collections' : 'Tables'} of {on.d.name}</button><button className={`btn sm ${backups ? 'pri' : ''}`} aria-pressed={!!backups} onClick={() => attempt(async () => setBackups(await own()))}>Backups of {on.d.name}</button></div>}
      {backups && <BackupsPage key={backups.id} db={backups} />}
      {on && !backups && <Tables key={on.key} src={{
        base: `${base}/db`, query: new URLSearchParams({ container: on.s.container, name: on.d.name }).toString(), label: `${on.d.name} in ${on.s.service || on.s.container}`,
        mongo: mongo ? { change: watching ? undefined : async (c) => ['db.mongo', `${(await own()).id}:${JSON.stringify(c)}`] } : undefined,
        change: watching || mongo ? undefined : async (sql) => ['db.sql', `${(await own()).id}:${sql}`],
      }} />}
      {restore && <RestoreInto base={base} s={restore} onClose={() => { setRestore(null) }} />}
      {login && <DBLogin base={base} s={login} onClose={() => setLogin(null)} onDone={() => { setLogin(null); reload() }} />}
    </>
  )
}

/** Makes a new database from a backup, which can be of another server. */
function RestoreInto({ base, s, onClose }: { base: string; s: DBServer; onClose: () => void }) {
  const { data, error, reload } = useData<{ points: Point[] }>(`/backups?engine=${s.engine}`)
  const [f, set] = useState({ backup: 0, name: '' })
  const act = useAction()
  const { watch } = useShell()
  const points = data?.points ?? []
  return (
    <Modal title={`Restore a backup into ${s.service || s.container}`} onClose={onClose}>
      {!data ? <Loading error={error} retry={reload} /> : !points.length ? <p className="mu">There is no backup of a {engineName(s)} database yet. Pick a database and open Backups to make one.</p> : (
        <form className="col" onSubmit={(e) => { e.preventDefault(); act.run(async () => { const j = await post<Job>(`${base}/db/restore`, { container: s.container, ...f }); onClose(); watch(j.id) }) }}>
          <p className="mu">This makes a new database and leaves the others alone.</p>
          <Field label="Backup"><select className="inp" required value={f.backup || ''} onChange={(e) => { const p = points.find((x) => x.id === +e.target.value); set({ backup: +e.target.value, name: f.name || (p ? `${p.detail.own!.name}_restored` : '') }) }}><option value="">Pick one</option>{points.map((p) => <option key={p.id} value={p.id}>{p.name}, {when(p.at)}</option>)}</select></Field>
          <Field label="Name of the new database"><input className="inp mono" required maxLength={63} value={f.name} onChange={(e) => set({ ...f, name: e.target.value })} /></Field>
          <Err text={act.error} />
          <div><button className="btn pri" disabled={act.busy}>Restore</button></div>
        </form>
      )}
    </Modal>
  )
}

function DBLogin({ base, s, onClose, onDone }: { base: string; s: DBServer; onClose: () => void; onDone: () => void }) {
  const [f, set] = useState({ user: s.login, password: '', source: '' })
  const act = useAction()
  const mongo = s.engine === 'mongo'
  return (
    <Modal title={`Login for ${s.service || s.container}`} onClose={onClose}>
      <form className="col" onSubmit={(e) => { e.preventDefault(); act.run(async () => { await api('PUT', `${base}/db/login`, { container: s.container, ...f }); onDone() }) }}>
        <p className="mu">A user that can only read is enough for looking; changes and restores need one that may do that. The panel tries the login first, and keeps it encrypted.</p>
        <Field label="User"><input className="inp" required autoFocus autoComplete="off" value={f.user} onChange={(e) => set({ ...f, user: e.target.value })} /></Field>
        <Field label="Password"><input className="inp" type="password" autoComplete="off" value={f.password} onChange={(e) => set({ ...f, password: e.target.value })} /></Field>
        {s.engine !== 'mysql' && <Field label={mongo ? 'Database the user was made in' : 'Database the user may open'} hint={mongo ? 'Leave it empty for admin. In a connection string this is authSource, or else the name after the last slash.' : 'Leave it empty for postgres.'}><input className="inp mono" placeholder={mongo ? 'admin' : 'postgres'} value={f.source} onChange={(e) => set({ ...f, source: e.target.value })} /></Field>}
        <Err text={act.error} />
        <div className="row"><button className="btn pri" disabled={act.busy}>{act.busy ? 'Trying it…' : 'Try and save'}</button></div>
      </form>
    </Modal>
  )
}

function Tables({ src }: { src: Source }) {
  const { base, query, mongo } = src
  const what = mongo ? 'Collections' : 'Tables'
  const [tables, setTables] = useState<Table[] | null>(null)
  const [error, setError] = useState('')
  const [table, setTable] = useState('')
  const [find, setFind] = useState('')
  const load = () => { setError(''); get<Table[]>(`${base}/tables?${query}`).then(setTables, (e) => setError(e.message)) }
  useEffect(load, [base, query])
  if (!tables) return <Panel title={what}><Loading error={error} retry={load} /></Panel>
  const shown = tables.filter((t) => t.name.toLowerCase().includes(find.toLowerCase()))
  return (
    <>
      <div className="data">
        <Panel title={`${what} (${tables.length})`} side={<button className="btn sm" onClick={load}>Refresh</button>}>
          {tables.length > 8 && <div className="pad" style={{ paddingBlock: 10 }}><input className="inp" aria-label={`Filter ${what.toLowerCase()}`} placeholder="Filter" value={find} onChange={(e) => setFind(e.target.value)} /></div>}
          <div style={{ maxHeight: 560, overflow: 'auto', padding: 6 }}>
            {shown.map((t) => <button key={t.name} className={`nav ${table === t.name ? 'on' : ''}`} style={{ justifyContent: 'space-between' }} aria-pressed={table === t.name} onClick={() => setTable(t.name)}><span className="mono wrap">{t.name}</span><span className="sm mu" style={{ whiteSpace: 'nowrap' }}>{t.view ? 'view' : `~${t.rows.toLocaleString()} · ${bytes(t.bytes)}`}</span></button>)}
            {!shown.length && <div className="empty">{tables.length ? 'Nothing matches.' : `This database has no ${what.toLowerCase()} yet.`}</div>}
          </div>
        </Panel>
        {table ? <Rows key={table} src={src} table={table} onChanged={load} /> : <section className="pn empty">{mongo ? 'Pick a collection to see its documents.' : 'Pick a table to see its rows.'}</section>}
      </div>
      <Slow src={src} />
      {!mongo && <Query src={src} onChanged={load} />}
    </>
  )
}

interface SlowList { running: { query: string; secs: number; user: string; state: string }[]; queries: { query: string; calls: number; avg: number; max: number; total: number; rows: number; read: number; note: string }[]; source: string; missing: string }
const took = (ms: number) => ms < 1 ? '< 1 ms' : ms < 1000 ? `${Math.round(ms)} ms` : ms < 60000 ? `${(ms / 1000).toFixed(1)} s` : ms < 3600000 ? `${Math.round(ms / 60000)} min` : `${(ms / 3600000).toFixed(1)} h`

/** What keeps the database busy. Only asked for when somebody wants to know. */
function Slow({ src }: { src: Source }) {
  const [d, setD] = useState<SlowList | null>(null)
  const [by, setBy] = useState<'total' | 'avg'>('total')
  const [open, setOpen] = useState('')
  const act = useAction()
  const load = () => act.run(async () => setD(await get<SlowList>(`${src.base}/slow?${src.query}`)))
  const list = d ? [...d.queries].sort((a, b) => b[by] - a[by]).slice(0, 50) : []
  const text = (q: string) => <button className="link mono wrap" style={{ color: 'inherit' }} aria-expanded={open === q} onClick={() => setOpen(open === q ? '' : q)}>{open === q || q.length < 160 ? q : q.slice(0, 160) + '…'}</button>
  return (
    <Panel title="Slow queries" side={d ? <div className="row"><button className={`btn sm ${by === 'total' ? 'pri' : ''}`} aria-pressed={by === 'total'} onClick={() => setBy('total')}>Most time in all</button><button className={`btn sm ${by === 'avg' ? 'pri' : ''}`} aria-pressed={by === 'avg'} onClick={() => setBy('avg')}>Slowest each</button><button className="btn sm" disabled={act.busy} onClick={load}>Refresh</button></div> : <button className="btn sm" disabled={act.busy} onClick={load}>{act.busy ? 'Looking…' : 'Show'}</button>}>
      <Err text={act.error} />
      {!d ? <p className="mu sm pad">What runs right now, and which queries take the most time. The numbers are ones that the database keeps itself.</p> : <>
        {d.running.length > 0 && <div className="scroll"><table><thead><tr><th>Running now</th><th>For</th><th>State</th></tr></thead><tbody>{d.running.map((q, i) => <tr key={i}><td>{text(q.query)}</td><td className="mono" style={{ whiteSpace: 'nowrap' }}>{took(q.secs * 1000)}</td><td className="sm">{q.state}{q.user && <div className="mu">{q.user}</div>}</td></tr>)}</tbody></table></div>}
        {d.missing ? <p className="note" style={{ margin: 16 }}>{d.missing}</p> : !list.length ? <div className="empty">Nothing slow is noted.</div>
          : <div className="scroll" style={{ maxHeight: 520 }}><table><thead><tr><th>Query</th><th>Runs</th><th>Average</th><th>Slowest</th><th>In all</th><th>Rows</th></tr></thead><tbody>{list.map((q) => <tr key={q.query}>
            <td>{text(q.query)}{q.note && <div className="c-wa sm">{q.note[0].toUpperCase() + q.note.slice(1)}</div>}</td><td className="mono">{q.calls.toLocaleString()}</td><td className="mono" style={{ whiteSpace: 'nowrap' }}>{took(q.avg)}</td><td className="mono" style={{ whiteSpace: 'nowrap' }}>{took(q.max)}</td><td className="mono" style={{ whiteSpace: 'nowrap' }}>{took(q.total)}</td><td className="mono" style={{ whiteSpace: 'nowrap' }}>{q.rows.toLocaleString()}{q.read >= 0 && ` of ${q.read.toLocaleString()}`}</td>
          </tr>)}</tbody></table></div>}
        <p className="mu sm pad">{d.source} {!d.missing && list.length > 0 && 'Values are left out. Rows are given back, and looked at where the database says so, on average. '}{!d.running.length && 'Nothing runs at the moment.'}</p>
      </>}
    </Panel>
  )
}

function Rows({ src: { base, query, mongo }, table, onChanged }: { src: Source; table: string; onChanged: () => void }) {
  const [again, setAgain] = useState(0)
  const [change, setChange] = useState<Row | null>(null)
  const [q, set] = useState({ offset: 0, sort: '', desc: false, column: '', find: '', filter: '' })
  const [ask, setAsk] = useState({ column: '', find: '', filter: '' })
  const [r, setR] = useState<Result | null>(null)
  const [error, setError] = useState('')
  const [structure, setStructure] = useState(false)
  const [cols, setCols] = useState<Column[]>([]) // a search that finds no document has no fields either
  useEffect(() => {
    let stale = false
    const p = new URLSearchParams({ table, offset: String(q.offset), sort: q.sort, desc: q.desc ? '1' : '', column: q.find ? q.column : '', find: q.find, filter: q.filter })
    get<Result>(`${base}/rows?${query}&${p}`).then((x) => { if (!stale) { setR(x); setError(''); if (x.schema?.length || !mongo) setCols(x.schema ?? []) } }, (e) => { if (!stale) setError(e.message) })
    return () => { stale = true }
  }, [base, query, table, q, again])
  return (
    <Panel title={<span className="mono wrap">{table}</span>} side={<>{mongo?.change && <button className="btn sm" onClick={() => setChange({})}>Change documents…</button>}<button className="btn sm" aria-pressed={structure} onClick={() => setStructure(!structure)}>{structure ? mongo ? 'Documents' : 'Rows' : mongo ? 'Fields' : 'Structure'}</button></>}>
      {change && mongo?.change && <MongoForm table={table} row={change} cols={cols} change={mongo.change} filter={q.filter} onClose={() => setChange(null)} onDone={() => { setAgain((n) => n + 1); onChanged() }} />}
      <Err text={error} />
      {!r ? !error && <Loading error="" /> : structure ? <div className="scroll"><table><thead><tr><th>{mongo ? 'Field' : 'Column'}</th><th>Type</th>{mongo ? <th>In every document here</th> : <><th>Empty allowed</th><th>Default</th></>}</tr></thead><tbody>{cols.map((c) => <tr key={c.name}><td className="mono"><b>{c.name}</b> {c.key && <span className="chip">key</span>}</td><td className="mono">{c.type}</td>{mongo ? <td>{c.null ? 'No' : 'Yes'}</td> : <><td>{c.null ? 'Yes' : 'No'}</td><td className="mono wrap">{c.default}</td></>}</tr>)}</tbody></table></div> : <>
        <form className="row pad" style={{ paddingBlock: 10 }} onSubmit={(e) => { e.preventDefault(); set({ ...q, ...ask, column: ask.column || cols[0]?.name || '', offset: 0 }) }}>
          <select className="inp" style={{ width: 170 }} aria-label={mongo ? 'Field to search' : 'Column to search'} value={ask.column || cols[0]?.name} onChange={(e) => setAsk({ ...ask, column: e.target.value })}>{cols.map((c) => <option key={c.name}>{c.name}</option>)}</select>
          <input className="inp" style={{ width: 200 }} aria-label="Text to find" placeholder={mongo ? 'text, number, date or ID' : 'contains…'} value={ask.find} onChange={(e) => setAsk({ ...ask, find: e.target.value })} />{mongo && <input className="inp mono grow" style={{ minWidth: 220 }} aria-label="MongoDB filter" placeholder='or a filter: {"total": {"$gt": 100}}' value={ask.filter} onChange={(e) => setAsk({ ...ask, filter: e.target.value })} />}<button className="btn sm">Find</button>
          {(q.find || q.filter) && <button type="button" className="btn sm" onClick={() => { setAsk({ column: '', find: '', filter: '' }); set({ ...q, column: '', find: '', filter: '', offset: 0 }) }}>Show all</button>}
        </form>
        <Grid r={r} mongo={!!mongo} onPick={mongo?.change && ((id) => setChange({ id }))} sort={{ by: q.sort, desc: q.desc }} onSort={(by) => set({ ...q, sort: by, desc: q.sort === by && !q.desc, offset: 0 })} />
        <div className="row between pad" style={{ paddingBlock: 10 }}><span className="mu sm">{r.rows?.length ? `${mongo ? 'Documents' : 'Rows'} ${q.offset + 1} to ${q.offset + r.rows.length}` : ''}</span><div className="row"><button className="btn sm" disabled={!q.offset} onClick={() => set({ ...q, offset: Math.max(0, q.offset - PAGE) })}>Previous</button><button className="btn sm" disabled={!r.more} onClick={() => set({ ...q, offset: q.offset + (r.rows?.length || PAGE) })}>Next</button></div></div>
      </>}
    </Panel>
  )
}

interface Row { id?: string }

/** Which document an _id means, written the way MongoDB's own tools do. */
function idFilter(id: string, type: string) {
  if (/^[0-9a-f]{24}$/.test(id) && !/^string$/i.test(type)) return `{"_id": {"$oid": "${id}"}}`
  if (/int|double/i.test(type) && !/string/i.test(type) && /^-?[\d.e+]+$/.test(id)) return `{"_id": ${id}}`
  return `{"_id": ${JSON.stringify(id)}}`
}

function MongoForm({ table, row, cols, filter, change, onClose, onDone }: { table: string; row: Row; cols: Column[]; filter: string; change: NonNullable<MongoChange['change']>; onClose: () => void; onDone: () => void }) {
  const { destroy } = useShell()
  const act = useAction()
  const type = cols.find((c) => c.name === '_id')?.type ?? ''
  const [f, set] = useState({ do: 'update', filter: row.id !== undefined ? idFilter(row.id, type) : filter || '{}', change: '{"$set": {"": ""}}' })
  const pick = (d: string) => set({ ...f, do: d, change: d === 'insert' ? '{"name": "value"}' : '{"$set": {"": ""}}' })
  const json = (text: string) => { try { JSON.parse(text); return '' } catch (e) { return (e as Error).message } }
  return (
    <Modal title={`Change documents of ${table}`} onClose={onClose} wide>
      <form className="col" onSubmit={(e) => {
        e.preventDefault()
        act.run(async () => {
          for (const [n, t] of [['filter', f.do === 'update' || f.do === 'delete' ? f.filter : '{}'], ['change', f.do === 'update' || f.do === 'insert' ? f.change : '{}']]) { const bad = json(t); if (bad) throw new Error(`The ${n} isn't valid JSON: ${bad}`) }
          const [kind, target] = await change({ table, do: f.do, filter: f.do === 'update' || f.do === 'delete' ? f.filter : '', change: f.do === 'update' || f.do === 'insert' ? f.change : '' })
          onClose(); destroy(kind, target, onDone)
        })
      }}>
        <Field label="What to do"><select className="inp" value={f.do} onChange={(e) => pick(e.target.value)}><option value="update">Change fields of the documents that match</option><option value="delete">Delete the documents that match</option><option value="insert">Add new documents</option><option value="drop">Delete the whole collection</option></select></Field>
        {(f.do === 'update' || f.do === 'delete') && <Field label="Which documents" hint={'{} means all of them. An ID is {"_id": {"$oid": "…"}}, a date {"$date": "2026-01-31T00:00:00Z"}.'}><textarea className="inp mono" rows={3} required value={f.filter} onChange={(e) => set({ ...f, filter: e.target.value })} /></Field>}
        {(f.do === 'update' || f.do === 'insert') && <Field label={f.do === 'update' ? 'What to set' : 'The document, or a list in [ ]'} hint={f.do === 'update' ? '$set, $unset, $inc, $push, $pull and $rename work, among others.' : 'Without an _id, MongoDB gives it one.'}><textarea className="inp mono" rows={8} required value={f.change} onChange={(e) => set({ ...f, change: e.target.value })} /></Field>}
        <Err text={act.error} />
        <div className="row"><button className="btn dan" disabled={act.busy}>See what it does…</button><span className="mu sm">The next step shows how many documents it hits. A backup is made before anything runs.</span></div>
      </form>
    </Modal>
  )
}

function Query({ src, onChanged }: { src: Source; onChanged: () => void }) {
  const { destroy } = useShell()
  const [sql, setSQL] = useState('SELECT ')
  const [r, setR] = useState<Result | null>(null)
  const act = useAction()
  return (
    <Panel title="SQL" side={<span className="mu sm">{src.label}, one statement at a time</span>}>
      <Suspense fallback={<Loading error="" />}><Editor path="query.sql" text={sql} onChange={setSQL} short /></Suspense>
      <div className="pad col">
        <div className="row"><button className="btn pri" disabled={act.busy || !sql.trim()} onClick={() => act.run(async () => { setR(null); setR(await post<Result>(`${src.base}/query?${src.query}`, { sql })) })}>{act.busy ? 'Running…' : 'Run (read only)'}</button>
          {src.change ? <><button className="btn dan" disabled={!sql.trim()} onClick={() => act.run(async () => { const [kind, target] = await src.change!(sql); destroy(kind, target, onChanged) })}>Run as a change…</button>
            <span className="mu sm">A change is confirmed in two steps and backed up first. DROP, TRUNCATE, DELETE and UPDATE show how many rows they hit{src.query ? '' : ", and don't run on a protected app"}.</span></>
            : <span className="mu sm">SELECT, WITH, SHOW and EXPLAIN work here. To run SQL that changes something, press Allow changes on the server's page first.</span>}</div>
        <Err text={act.error} />
      </div>
      {r && <><Grid r={r} /><p className="mu sm pad" style={{ paddingBlock: 10 }}>{r.rows?.length ?? 0} rows in {r.ms} ms{r.more && '. Only the first part is shown, so add a LIMIT or narrow it down'}.</p></>}
    </Panel>
  )
}
