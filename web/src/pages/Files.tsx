import { Suspense, lazy, useEffect, useMemo, useRef, useState } from 'react'
import { ApiError, ago, api, bytes, get, post, type App } from '../api'
import { Err, Icon, Loading, Modal, useAction, useShell } from '../ui'

const Editor = lazy(() => import('./Editor'))

interface Entry { name: string; dir: boolean; link?: string; size: number; modified: string; mode: string }
interface List { path: string; writable: boolean; entries: Entry[]; more: boolean }
interface Chunk { size: number; offset: number; data: string | null; mode: string; writable: boolean; masked: boolean; sum?: string }
interface Trashed { id: string; path: string; why: string; dir: boolean; size: number; at: string; purgeAt: string }

const raw = (b64: string | null) => Uint8Array.from(atob(b64 ?? ''), (c) => c.charCodeAt(0))
/** Sends a file in pieces, so its size and a shaky line don't matter. */
async function send(url: string, f: File, onPart: (done: number) => void) {
  const PART = 8 * 1024 * 1024
  if (f.size <= PART) return api('POST', url, f)
  const id = [...crypto.getRandomValues(new Uint8Array(12))].map((b) => b.toString(16).padStart(2, '0')).join('')
  for (let at = 0; at < f.size; at += PART) {
    const more = at + PART < f.size
    for (let n = 1; ; n++) {
      try { await api('POST', `${url}&upload=${id}&offset=${at}${more ? '&more=1' : ''}`, f.slice(at, at + PART)); break } catch (e) {
        // Only a broken line is worth another try, and not for the last piece: it may have arrived.
        if (!(e instanceof ApiError) || ![0, 503, 504].includes(e.status) || n === 5 || !more) throw e
        await new Promise((r) => setTimeout(r, 1000 * n))
      }
    }
    onPart(Math.min(f.size, at + PART))
  }
}
const join = (dir: string, name: string) => (dir === '.' ? name : `${dir}/${name}`)

export function Files({ app }: { app: App }) {
  const { attempt, toast, destroy } = useShell()
  const [dir, setDir] = useState(app.live ? 'current' : app.spec.repo || (app.spec.kind ?? 'node') === 'node' ? 'shared' : 'shared/public')
  const [list, setList] = useState<List | null>(null)
  const [error, setError] = useState('')
  const [file, setFile] = useState('')
  const [round, setRound] = useState(0)
  const [ask, setAsk] = useState<'' | 'file' | 'folder' | 'rename' | 'trash'>('')
  const [sending, setSending] = useState('')
  const pick = useRef<HTMLInputElement>(null)
  const base = `/apps/${app.id}`
  const reload = () => setRound((r) => r + 1)
  useEffect(() => {
    let stale = false
    get<List>(`${base}/files?path=${encodeURIComponent(dir)}`).then((l) => { if (!stale) { setList(l); setError('') } }, (e) => { if (!stale) { setList(null); setError(e.message) } })
    return () => { stale = true }
  }, [base, dir, round])
  const open = (d: string) => { setDir(d); setFile('') }
  const upload = async (files: FileList | null) => {
    for (const f of files ?? []) {
      if (f.size > 10 * 1024 ** 3) { toast(`${f.name} is over 10 GB.`, true); continue }
      setSending(f.name)
      const target = `${base}/upload?path=${encodeURIComponent(join(dir, f.name))}`
      const taken = list?.entries.some((e) => e.name === f.name)
      if (taken && !confirmReplace(f.name)) continue
      await attempt(() => send(target + (taken ? '&replace=1' : ''), f, (n) => setSending(`${f.name} ${Math.floor((100 * n) / f.size)}%`)), `${f.name} uploaded.`)
    }
    setSending(''); reload()
    if (pick.current) pick.current.value = ''
  }
  const parts = dir === '.' ? [] : dir.split('/')
  return (
    <>
      <Search app={app} onOpen={(p) => { setDir(p.includes('/') ? p.slice(0, p.lastIndexOf('/')) : '.'); setFile(p) }} />
      <div className="files">
        <section className="pn" onDragOver={(e) => { if (list?.writable) e.preventDefault() }} onDrop={(e) => { if (list?.writable) { e.preventDefault(); upload(e.dataTransfer.files) } }}>
          <header>
            <h2 className="mono wrap"><button className="link" onClick={() => open('.')}>{app.name}</button>{parts.map((p, i) => <span key={i}> / <button className="link" onClick={() => open(parts.slice(0, i + 1).join('/'))}>{p}</button></span>)}</h2>
            <div className="row"><a className="btn sm" href={`/api${base}/zip?path=${encodeURIComponent(dir)}`} download>Download folder</a><button className="btn sm" onClick={() => setAsk('trash')}>Trash</button></div>
          </header>
          {!list ? <Loading error={error} retry={reload} /> : <>
            {list.writable ? <div className="row pad" style={{ paddingBlock: 10, borderBottom: '1px solid var(--bd)' }}>
              <button className="btn sm" onClick={() => setAsk('file')}>New file</button><button className="btn sm" onClick={() => setAsk('folder')}>New folder</button>
              <button className="btn sm" disabled={!!sending} onClick={() => pick.current?.click()}>{sending ? `Uploading ${sending}…` : 'Upload'}</button><span className="mu sm">or drop files here</span>
              <input type="file" multiple hidden ref={pick} onChange={(e) => upload(e.target.files)} />
            </div> : <p className="mu sm pad" style={{ paddingBlock: 10, borderBottom: '1px solid var(--bd)' }}>Read only. Each deploy builds a fresh release, so change code in Git. Files in shared/ can be edited.</p>}
            <div className="scroll"><table><thead><tr><th>Name</th><th>Size</th><th>Modified</th><th>Mode</th></tr></thead><tbody>
              {dir !== '.' && <tr><td colSpan={4}><button className="link" onClick={() => open(parts.slice(0, -1).join('/') || '.')}>..</button></td></tr>}
              {list.entries.map((e) => {
                const p = join(dir, e.name)
                return (
                  <tr key={e.name} className={file === p ? 'sel' : ''}>
                    <td><span className="row" style={{ flexWrap: 'nowrap' }}><span className="mu"><Icon name={e.dir ? 'folder' : 'file'} /></span><span className="wrap"><button className="link" onClick={() => (e.dir ? open(p) : setFile(p))}>{e.name}{e.dir && '/'}</button>{e.link && <div className="mono mu">→ {e.link}</div>}</span></span></td>
                    <td className="mono" style={{ whiteSpace: 'nowrap' }}>{e.dir ? '' : bytes(e.size)}</td><td className="sm mu" style={{ whiteSpace: 'nowrap' }}>{ago(e.modified)}</td><td className="mono mu">{e.mode}</td>
                  </tr>
                )
              })}
              {!list.entries.length && <tr><td colSpan={4} className="mu">Empty folder</td></tr>}
            </tbody></table></div>
            {list.more && <p className="pad mu sm">Only the first 2,000 entries are shown.</p>}
            {list.writable && dir !== 'shared' && <div className="pad row" style={{ borderTop: '1px solid var(--bd)' }}><button className="btn sm dan" onClick={() => destroy('file.delete', `${app.id}:${dir}`, () => open(parts.slice(0, -1).join('/')))}>Delete this folder…</button></div>}
          </>}
        </section>
        {file ? <Viewer key={file + round} app={app} path={file} onChanged={reload} onOpen={open} onRename={() => setAsk('rename')} onDelete={() => destroy('file.delete', `${app.id}:${file}`, () => { setFile(''); reload() })} /> : <section className="pn empty">Pick a file to view it.</section>}
      </div>
      {(ask === 'file' || ask === 'folder' || ask === 'rename') && <Name title={{ file: 'New file', folder: 'New folder', rename: 'Rename' }[ask]} start={ask === 'rename' ? file.split('/').at(-1)! : ''} onClose={() => setAsk('')} submit={async (n) => {
        const p = join(dir, n)
        if (ask === 'folder') await post(`${base}/folder`, { path: p })
        else if (ask === 'file') await api('PUT', `${base}/file`, { path: p, text: '', create: true })
        else await post(`${base}/rename`, { from: file, to: p })
        if (ask !== 'folder') setFile(p)
        setAsk(''); reload()
      }} />}
      {ask === 'trash' && <Trash app={app} onClose={() => setAsk('')} onDone={() => { setAsk(''); reload() }} />}
    </>
  )
}

// The old version goes to the trash, so a plain question is enough here.
const confirmReplace = (name: string) => window.confirm(`${name} already exists. Replace it? The current one goes to the trash for 7 days.`)

function Name({ title, start, onClose, submit }: { title: string; start: string; onClose: () => void; submit: (n: string) => Promise<void> }) {
  const [n, set] = useState(start)
  const act = useAction()
  return (
    <Modal title={title} onClose={onClose}>
      <form className="col" onSubmit={(e) => { e.preventDefault(); act.run(() => submit(n.trim())) }}>
        <label>Name<input className="inp mono" autoFocus required pattern="[^\/]+" title="No slashes" value={n} onChange={(e) => set(e.target.value)} /></label>
        <Err text={act.error} /><div><button className="btn pri" disabled={act.busy || !n.trim() || n === start}>{title}</button></div>
      </form>
    </Modal>
  )
}

function Viewer({ app, path, onChanged, onOpen, onRename, onDelete }: { app: App; path: string; onChanged: () => void; onOpen: (dir: string) => void; onRename: () => void; onDelete: () => void }) {
  const { toast, attempt } = useShell()
  const [c, setC] = useState<Chunk | null>(null)
  const [error, setError] = useState('')
  const [draft, setDraft] = useState<string | null>(null)
  const [review, setReview] = useState(false)
  const act = useAction()
  const q = encodeURIComponent(path)
  useEffect(() => {
    let stale = false
    get<Chunk>(`/apps/${app.id}/file?path=${q}`).then(async (f) => {
      // Big files, usually logs, open at the end.
      if (!f.sum && !f.masked && f.size > 0) f = await get<Chunk>(`/apps/${app.id}/file?path=${q}&offset=${-512 * 1024}`)
      if (!stale) setC(f)
    }).catch((e) => { if (!stale) setError(e.message) })
    return () => { stale = true }
  }, [app.id, q])
  const { text, binary } = useMemo(() => {
    const b = raw(c?.data ?? null)
    try { return { text: new TextDecoder('utf-8', { fatal: !!c?.sum }).decode(b), binary: b.includes(0) } } catch { return { text: '', binary: true } }
  }, [c])
  if (!c) return <section className="pn"><Loading error={error} /></section>
  const editable = c.writable && !!c.sum && !binary
  return (
    <section className="pn">
      <header>
        <h2 className="mono wrap">{path.split('/').at(-1)}</h2>
        <div className="row">
          {draft === null ? <>
            {!c.masked && <a className="btn sm" href={`/api/apps/${app.id}/download?path=${q}`} download>Download</a>}
            {editable && <button className="btn sm" onClick={() => setDraft(text)}>Edit</button>}
            {c.writable && /\.zip$/i.test(path) && <button className="btn sm" onClick={() => attempt(async () => { const r = await post<{ path: string }>(`/apps/${app.id}/unzip`, { path }); toast(`Unpacked into ${r.path}.`); onChanged(); onOpen(r.path) })}>Unpack</button>}
            {c.writable && <><button className="btn sm" onClick={onRename}>Rename</button><button className="btn sm dan" onClick={onDelete}>Delete…</button></>}
          </> : <><button className="btn sm" onClick={() => setDraft(null)}>Cancel</button><button className="btn sm pri" disabled={draft === text} onClick={() => setReview(true)}>Review changes</button></>}
        </div>
      </header>
      {c.masked && <p className="mu sm pad" style={{ paddingBlock: 10 }}>Values are hidden here. Env vars are managed in the Env vars tab.</p>}
      {!c.sum && !c.masked && <p className="mu sm pad" style={{ paddingBlock: 10 }}>Showing the last 512 KB of {bytes(c.size)}.</p>}
      {/\.(png|jpe?g|gif|webp|ico)$/i.test(path) && c.size > 0 && c.size <= 8 << 20 ? <div className="pad" style={{ textAlign: 'center' }}><img src={`/api/apps/${app.id}/image?path=${q}`} alt={path} style={{ maxWidth: '100%', maxHeight: 520 }} /></div> : binary ? <div className="empty">This isn't a text file. Download it to look inside.</div>
        : text.length > 1 << 20 || c.offset ? <div className="code" tabIndex={0} aria-label={`Contents of ${path}`}><span /><pre>{text}</pre></div>
        : <Suspense fallback={<Loading error="" />}><Editor key={draft === null ? 'view' : 'edit'} path={path} text={text} onChange={draft === null ? undefined : setDraft} /></Suspense>}
      <div className="line mu sm"><span>{bytes(c.size)} · mode {c.mode} · {c.writable ? 'editable' : 'read only'}</span></div>
      {review && draft !== null && (
        <Modal title={`Save ${path}`} onClose={() => setReview(false)} wide>
          <Diff a={text} b={draft} /><Err text={act.error} />
          <div className="row between"><span className="mu sm">The current version goes to the trash for 7 days.</span>
            <button className="btn pri" disabled={act.busy} onClick={() => act.run(async () => { await api('PUT', `/apps/${app.id}/file`, { path, text: draft, ifSum: c.sum }); toast('Saved.'); setReview(false); onChanged() })}>Save file</button></div>
        </Modal>
      )}
    </section>
  )
}

/** Line diff: common start and end are skipped, the middle is compared. */
export function diffLines(a: string, b: string): [' ' | '+' | '-', string][] {
  const x = a.split('\n'), y = b.split('\n')
  let s = 0
  while (s < x.length && s < y.length && x[s] === y[s]) s++
  let e = 0
  while (e < x.length - s && e < y.length - s && x[x.length - 1 - e] === y[y.length - 1 - e]) e++
  const m = x.slice(s, x.length - e), n = y.slice(s, y.length - e)
  const mid: [' ' | '+' | '-', string][] = []
  if (m.length * n.length > 4e6) mid.push(...m.map((l) => ['-', l] as ['-', string]), ...n.map((l) => ['+', l] as ['+', string]))
  else {
    const w = n.length + 1, t = new Uint32Array((m.length + 1) * w)
    for (let i = m.length - 1; i >= 0; i--) for (let j = n.length - 1; j >= 0; j--) t[i * w + j] = m[i] === n[j] ? t[(i + 1) * w + j + 1] + 1 : Math.max(t[(i + 1) * w + j], t[i * w + j + 1])
    let i = 0, j = 0
    while (i < m.length || j < n.length) {
      if (i < m.length && j < n.length && m[i] === n[j]) { mid.push([' ', m[i++]]); j++ }
      else if (j >= n.length || (i < m.length && t[(i + 1) * w + j] >= t[i * w + j + 1])) mid.push(['-', m[i++]])
      else mid.push(['+', n[j++]])
    }
  }
  return [...x.slice(Math.max(0, s - 3), s).map((l) => [' ', l] as [' ', string]), ...mid, ...x.slice(x.length - e, x.length - e + 3).map((l) => [' ', l] as [' ', string])]
}

function Diff({ a, b }: { a: string; b: string }) {
  const d = useMemo(() => diffLines(a, b), [a, b])
  return <div className="diff" tabIndex={0} aria-label="Changes">{d.map(([k, l], i) => <div key={i} className={k === '+' ? 'add' : k === '-' ? 'del' : ''}>{k} {l}</div>)}</div>
}

function Trash({ app, onClose, onDone }: { app: App; onClose: () => void; onDone: () => void }) {
  const { toast } = useShell()
  const [list, setList] = useState<Trashed[] | null>(null)
  const act = useAction()
  useEffect(() => { act.run(async () => setList(await get(`/apps/${app.id}/trash`))) }, [app.id])
  return (
    <Modal title="Trash" onClose={onClose} wide>
      <Err text={act.error} />{list && !list.length && <span className="mu">Nothing in the trash. Deleted and replaced files stay here for 7 days.</span>}
      {list?.map((t) => (
        <div key={t.id} className="row between" style={{ flexWrap: 'nowrap' }}>
          <span className="wrap"><span className="mono">{t.path}</span> <span className="mu sm">{t.why === 'replaced' ? 'earlier version' : 'deleted'} · {ago(t.at)}{!t.dir && ` · ${bytes(t.size)}`}</span></span>
          <button className="btn sm" disabled={act.busy} onClick={() => act.run(async () => { await post(`/apps/${app.id}/trash/restore`, { id: t.id }); toast(`${t.path} is back.`); onDone() })}>Restore</button>
        </div>
      ))}
    </Modal>
  )
}

function Search({ app, onOpen }: { app: App; onOpen: (p: string) => void }) {
  const [q, setQ] = useState('')
  const [hits, setHits] = useState<{ path: string; line?: number; text?: string }[] | null>(null)
  const [state, setState] = useState('')
  const es = useRef<EventSource | null>(null)
  useEffect(() => () => es.current?.close(), [])
  const run = () => {
    es.current?.close(); setHits([]); setState('Searching…')
    const s = (es.current = new EventSource(`/api/apps/${app.id}/search?q=${encodeURIComponent(q)}`))
    s.addEventListener('hit', (e) => setHits((h) => [...(h ?? []), JSON.parse((e as MessageEvent).data)]))
    s.addEventListener('end', (e) => { setState(JSON.parse((e as MessageEvent).data)); s.close() })
    s.onerror = () => { s.close(); setState("The search couldn't finish.") }
  }
  return (
    <section className="pn">
      <form className="row pad" onSubmit={(e) => { e.preventDefault(); run() }}>
        <input className="inp grow" style={{ width: 'auto' }} aria-label="Search in files" placeholder="Search file names and contents" value={q} onChange={(e) => setQ(e.target.value)} minLength={2} />
        <button className="btn" disabled={q.trim().length < 2}>Search</button>{hits && <button type="button" className="btn bare" onClick={() => { es.current?.close(); setHits(null); setState('') }}>Clear</button>}
      </form>
      {hits && <div style={{ maxHeight: 300, overflow: 'auto', borderTop: '1px solid var(--bd)' }}>
        {hits.map((h, i) => <div className="line" key={i}><button className="link mono wrap" onClick={() => onOpen(h.path)}>{h.path}{h.line ? `:${h.line}` : ''}</button><span className="mono mu wrap">{h.text}</span></div>)}
        {(state || !hits.length) && <div className="line mu">{state || 'Nothing found.'}</div>}{hits.length >= 200 && <div className="line mu">Stopped at 200 results.</div>}
      </div>}
    </section>
  )
}
