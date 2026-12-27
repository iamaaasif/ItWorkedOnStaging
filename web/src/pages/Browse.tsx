import { Suspense, lazy, useEffect, useState } from 'react'
import { bytes, get, post, useData, type AppDatabase } from '../api'
import { Err, Loading, Panel, useAction, useShell } from '../ui'

const Editor = lazy(() => import('./Editor'))

interface Table { name: string; view: boolean; rows: number; bytes: number }
interface Column { name: string; type: string; null: boolean; key: boolean; default: string }
interface Result { columns: string[] | null; rows: (string | null)[][] | null; more: boolean; schema?: Column[]; changed: number; ms: number }
const PAGE = 50

function Grid({ r, sort, onSort }: { r: Result; sort?: { by: string; desc: boolean }; onSort?: (by: string) => void }) {
  const [open, setOpen] = useState<number | null>(null)
  const cols = r.columns ?? [], rows = r.rows ?? []
  useEffect(() => setOpen(null), [r])
  return (
    <>
      <div className="scroll" style={{ maxHeight: 520, overflow: 'auto' }} tabIndex={0} aria-label="Rows"><table className="grid"><thead><tr>{cols.map((c, i) => (
        <th key={i} aria-sort={sort?.by === c ? (sort.desc ? 'descending' : 'ascending') : undefined}>{onSort ? <button className="link" style={{ color: 'inherit' }} onClick={() => onSort(c)}>{c}{sort?.by === c && (sort.desc ? ' ↓' : ' ↑')}</button> : c}</th>
      ))}</tr></thead><tbody>{rows.map((row, i) => (
        <tr key={i} className={open === i ? 'sel' : ''} onClick={() => setOpen(open === i ? null : i)} style={{ cursor: 'pointer' }}>{row.map((v, j) => <td key={j} className="mono">{v === null ? <span className="mu">NULL</span> : v.length > 80 ? v.slice(0, 80) + '…' : v}</td>)}</tr>
      ))}</tbody></table></div>
      {!rows.length && <div className="empty">No rows.</div>}
      {open !== null && rows[open] && <div className="col tight pad" style={{ borderTop: '1px solid var(--bd)' }}>{cols.map((c, j) => <div key={j} className="row" style={{ alignItems: 'baseline', flexWrap: 'nowrap' }}><b className="sm wrap" style={{ width: 150, flex: 'none' }}>{c}</b><span className="mono wrap pre">{rows[open][j] ?? <span className="mu">NULL</span>}</span></div>)}</div>}
    </>
  )
}

/** What the browser looks into. With change set, it can change it too. */
interface Source { base: string; query: string; label: string; change?: number }

/** Looks into an app's database. Reading is free; changes go through the two steps. */
export const Browser = ({ db }: { db: AppDatabase }) => <Tables src={{ base: `/databases/${db.id}`, query: '', label: `${db.engine === 'pg' ? 'PostgreSQL' : 'MySQL'} as ${db.user}`, change: db.id }} />

interface DBServer { container: string; service: string; engine: string; version: string; databases: { name: string; bytes: number }[]; problem: string }

/** Looks into the databases that run in Docker. That only reads. */
export function DockerDatabases({ base, server, watching }: { base: string; server: string; watching: boolean }) {
  const { data, error, reload } = useData<DBServer[]>(`${base}/db`)
  const [at, setAt] = useState('')
  if (!data) return <Panel title="Databases"><Loading error={error} retry={reload} /></Panel>
  const all = data.flatMap((s) => s.databases.map((d) => ({ key: `${s.container}/${d.name}`, s, d })))
  const on = all.find((x) => x.key === at) ?? all.find((x) => x.d.bytes > 0) ?? all[0]
  return (
    <>
      <Panel title="Databases" side={<button className="btn sm" onClick={reload}>Refresh</button>}>
        {data.map((s) => <div className="line" key={s.container} style={{ alignItems: 'center' }}>
          <span className="grow wrap"><b>{s.service || s.container}</b><div className="mu sm">{s.engine === 'pg' ? 'PostgreSQL' : /maria/i.test(s.version) ? 'MariaDB' : 'MySQL'} {s.version.split(/[ -]/)[0]}</div>{s.problem && <div className="sm">Can't be looked at: {s.problem}</div>}</span>
          <span className="row">{s.databases.map((d) => { const key = `${s.container}/${d.name}`; return <button key={key} className={`btn sm ${on?.key === key ? 'pri' : ''}`} aria-pressed={on?.key === key} onClick={() => setAt(key)}>{d.name} · {bytes(d.bytes)}</button> })}</span>
        </div>)}
        {!data.length && <div className="empty">No PostgreSQL, MySQL or MariaDB container was found here.</div>}
        {!!data.length && <p className="mu sm pad">You can only read here{watching && `, which changes nothing on ${server}, so it works while the server is watch-only`}. A query is stopped after 10 seconds, and what you open is kept in the activity log.</p>}
      </Panel>
      {on && <Tables key={on.key} src={{ base: `${base}/db`, query: new URLSearchParams({ container: on.s.container, name: on.d.name }).toString(), label: `${on.d.name} in ${on.s.service || on.s.container}` }} />}
    </>
  )
}

function Tables({ src }: { src: Source }) {
  const { base, query } = src
  const [tables, setTables] = useState<Table[] | null>(null)
  const [error, setError] = useState('')
  const [table, setTable] = useState('')
  const [find, setFind] = useState('')
  const load = () => { setError(''); get<Table[]>(`${base}/tables?${query}`).then(setTables, (e) => setError(e.message)) }
  useEffect(load, [base, query])
  if (!tables) return <Panel title="Tables"><Loading error={error} retry={load} /></Panel>
  const shown = tables.filter((t) => t.name.toLowerCase().includes(find.toLowerCase()))
  return (
    <>
      <div className="data">
        <Panel title={`Tables (${tables.length})`} side={<button className="btn sm" onClick={load}>Refresh</button>}>
          {tables.length > 8 && <div className="pad" style={{ paddingBlock: 10 }}><input className="inp" aria-label="Filter tables" placeholder="Filter" value={find} onChange={(e) => setFind(e.target.value)} /></div>}
          <div style={{ maxHeight: 560, overflow: 'auto', padding: 6 }}>
            {shown.map((t) => <button key={t.name} className={`nav ${table === t.name ? 'on' : ''}`} style={{ justifyContent: 'space-between' }} aria-pressed={table === t.name} onClick={() => setTable(t.name)}><span className="mono wrap">{t.name}</span><span className="sm mu" style={{ whiteSpace: 'nowrap' }}>{t.view ? 'view' : `~${t.rows.toLocaleString()} · ${bytes(t.bytes)}`}</span></button>)}
            {!shown.length && <div className="empty">{tables.length ? 'Nothing matches.' : 'This database has no tables yet.'}</div>}
          </div>
        </Panel>
        {table ? <Rows key={table} src={src} table={table} /> : <section className="pn empty">Pick a table to see its rows.</section>}
      </div>
      <Query src={src} onChanged={load} />
    </>
  )
}

function Rows({ src: { base, query }, table }: { src: Source; table: string }) {
  const [q, set] = useState({ offset: 0, sort: '', desc: false, column: '', find: '' })
  const [ask, setAsk] = useState({ column: '', find: '' })
  const [r, setR] = useState<Result | null>(null)
  const [error, setError] = useState('')
  const [structure, setStructure] = useState(false)
  useEffect(() => {
    let stale = false
    const p = new URLSearchParams({ table, offset: String(q.offset), sort: q.sort, desc: q.desc ? '1' : '', column: q.find ? q.column : '', find: q.find })
    get<Result>(`${base}/rows?${query}&${p}`).then((x) => { if (!stale) { setR(x); setError('') } }, (e) => { if (!stale) setError(e.message) })
    return () => { stale = true }
  }, [base, query, table, q])
  const cols = r?.schema ?? []
  return (
    <Panel title={<span className="mono wrap">{table}</span>} side={<button className="btn sm" aria-pressed={structure} onClick={() => setStructure(!structure)}>{structure ? 'Rows' : 'Structure'}</button>}>
      <Err text={error} />
      {!r ? !error && <Loading error="" /> : structure ? <div className="scroll"><table><thead><tr><th>Column</th><th>Type</th><th>Empty allowed</th><th>Default</th></tr></thead><tbody>{cols.map((c) => <tr key={c.name}><td className="mono"><b>{c.name}</b> {c.key && <span className="chip">key</span>}</td><td className="mono">{c.type}</td><td>{c.null ? 'Yes' : 'No'}</td><td className="mono wrap">{c.default}</td></tr>)}</tbody></table></div> : <>
        <form className="row pad" style={{ paddingBlock: 10 }} onSubmit={(e) => { e.preventDefault(); set({ ...q, ...ask, column: ask.column || cols[0]?.name || '', offset: 0 }) }}>
          <select className="inp" style={{ width: 170 }} aria-label="Column to search" value={ask.column || cols[0]?.name} onChange={(e) => setAsk({ ...ask, column: e.target.value })}>{cols.map((c) => <option key={c.name}>{c.name}</option>)}</select>
          <input className="inp" style={{ width: 200 }} aria-label="Text to find" placeholder="contains…" value={ask.find} onChange={(e) => setAsk({ ...ask, find: e.target.value })} /><button className="btn sm">Find</button>
          {q.find && <button type="button" className="btn sm" onClick={() => { setAsk({ column: '', find: '' }); set({ ...q, column: '', find: '', offset: 0 }) }}>Show all</button>}
        </form>
        <Grid r={r} sort={{ by: q.sort, desc: q.desc }} onSort={(by) => set({ ...q, sort: by, desc: q.sort === by && !q.desc, offset: 0 })} />
        <div className="row between pad" style={{ paddingBlock: 10 }}><span className="mu sm">{r.rows?.length ? `Rows ${q.offset + 1} to ${q.offset + r.rows.length}` : ''}</span><div className="row"><button className="btn sm" disabled={!q.offset} onClick={() => set({ ...q, offset: Math.max(0, q.offset - PAGE) })}>Previous</button><button className="btn sm" disabled={!r.more} onClick={() => set({ ...q, offset: q.offset + PAGE })}>Next</button></div></div>
      </>}
    </Panel>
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
          {src.change ? <><button className="btn dan" disabled={!sql.trim()} onClick={() => destroy('database.sql', `${src.change}:${sql}`, onChanged)}>Run as a change…</button>
            <span className="mu sm">A change is confirmed in two steps and backed up first. DROP, TRUNCATE, DELETE and UPDATE show how many rows they hit, and don't run on a protected app.</span></>
            : <span className="mu sm">SELECT, WITH, SHOW and EXPLAIN work here. SQL that changes a database in Docker isn't possible in the panel.</span>}</div>
        <Err text={act.error} />
      </div>
      {r && <><Grid r={r} /><p className="mu sm pad" style={{ paddingBlock: 10 }}>{r.rows?.length ?? 0} rows in {r.ms} ms{r.more && '. Only the first part is shown, so add a LIMIT or narrow it down'}.</p></>}
    </Panel>
  )
}
