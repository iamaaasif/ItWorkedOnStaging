import { Suspense, lazy, useEffect, useMemo, useState } from 'react'
import { ApiError, ago, bytes, get, post } from '../api'
import { Code2FA, Err, Icon, Loading, Modal, useAction, useShell } from '../ui'
import { withoutSystem } from '../systemFiles'

const Editor = lazy(() => import('./Editor'))

interface Entry { name: string; dir: boolean; link?: string; size: number; modified: string; mode: string }
interface List { path: string; entries: Entry[]; more: boolean }
interface Chunk { size: number; offset: number; data: string | null; mode: string; sum?: string }

const LAST = 512 * 1024
const under = (dir: string, name: string) => (dir === '/' ? '/' : dir + '/') + name
const locked = (e: unknown) => e instanceof ApiError && e.status === 403 && e.message.includes('2FA')

/** The files of a server, or of a container. It only reads. */
export function ServerFiles({ base, name, container, start = '/' }: { base: string; name: string; container?: string; start?: string }) {
  const { toast } = useShell()
  const [dir, setDir] = useState(start)
  const [typed, setTyped] = useState(start)
  const [list, setList] = useState<List | null>(null)
  const [error, setError] = useState('')
  const [file, setFile] = useState('')
  const [round, setRound] = useState(0)
  const [packing, setPacking] = useState(false)
  const [ask, setAsk] = useState<(() => void) | null>(null)
  const url = (what: string, path: string) => `${base}/files${what}?path=${encodeURIComponent(path)}${container ? `&container=${encodeURIComponent(container)}` : ''}`
  const at = url('', dir)
  useEffect(() => {
    let stale = false
    const load = async () => {
      const l = await get<List>(at)
      if (container) return l
      const entries = withoutSystem(dir, l.entries)
      if (dir === '/') { // sites are often in /var/www, and the rest of /var isn't shown
        const www = await get<List>(url('', '/var')).then((v) => v.entries.find((e) => e.name === 'www' && e.dir), () => undefined)
        if (www) entries.push({ ...www, name: 'var/www' })
      }
      return { ...l, entries }
    }
    load().then((l) => { if (!stale) { setList(l); setError('') } }, (e) => { if (!stale) { setList(null); setError(e.message) } })
    return () => { stale = true }
  }, [at, round])
  const open = (d: string) => { setDir(d); setTyped(d); setFile('') }
  const save = (href: string) => { const a = document.createElement('a'); a.href = '/api' + href; a.download = ''; a.click() }
  const pack = async () => {
    setPacking(true)
    try {
      const s = await get<{ files: number; bytes: number }>(url('/size', dir))
      toast(`Packing ${s.files.toLocaleString()} files, ${bytes(s.bytes)}. The download starts now.`)
      save(url('/zip', dir))
    } catch (e) { if (locked(e)) setAsk(() => pack); else toast((e as Error).message, true) }
    setPacking(false)
  }
  // A download would hold the system's files too, which aren't shown here.
  const partial = !container && (dir === '/' || dir === '/var')
  const parts = dir === '/' ? [] : dir.slice(1).split('/')
  return (
    <>
      <div className="files">
        <section className="pn">
          <header>
            <h2 className="mono wrap"><button className="link" onClick={() => open('/')}>{name}</button>{parts.map((p, i) => <span key={i}> / <button className="link" onClick={() => open('/' + parts.slice(0, i + 1).join('/'))}>{p}</button></span>)}</h2>
            {!partial && <button className="btn sm" disabled={packing || !list} onClick={pack}>{packing ? 'Counting…' : 'Download folder'}</button>}
          </header>
          <form className="row pad" style={{ paddingBlock: 10, borderBottom: '1px solid var(--bd)', flexWrap: 'nowrap' }} onSubmit={(e) => { e.preventDefault(); const d = '/' + typed.split('/').filter(Boolean).join('/'); d === dir ? setRound(round + 1) : open(d) }}>
            <input className="inp mono grow" aria-label="Go to folder" spellCheck={false} value={typed} onChange={(e) => setTyped(e.target.value)} /><button className="btn sm">Go</button>
          </form>
          {!list ? <><Loading error={error} retry={() => setRound(round + 1)} />{dir !== '/' && <div className="pad"><button className="link" onClick={() => open('/' + parts.slice(0, -1).join('/'))}>Back up one folder</button></div>}</> : <>
            <div className="scroll"><table><thead><tr><th>Name</th><th>Size</th><th>Modified</th><th>Mode</th></tr></thead><tbody>
              {dir !== '/' && <tr><td colSpan={4}><button className="link" onClick={() => open('/' + parts.slice(0, -1).join('/'))}>..</button></td></tr>}
              {list.entries.map((e) => {
                const p = under(dir, e.name)
                return (
                  <tr key={e.name} className={file === p ? 'sel' : ''}>
                    <td><span className="row" style={{ flexWrap: 'nowrap' }}><span className="mu"><Icon name={e.dir ? 'folder' : 'file'} /></span><span className="wrap"><button className="link" onClick={() => (e.dir ? open(p) : setFile(p))}>{e.name}{e.dir && '/'}</button>{e.link && <div className="mono mu">→ {e.link}</div>}</span></span></td>
                    <td className="mono" style={{ whiteSpace: 'nowrap' }}>{e.dir || e.link ? '' : bytes(e.size)}</td><td className="sm mu" style={{ whiteSpace: 'nowrap' }}>{ago(e.modified)}</td><td className="mono mu">{e.mode}</td>
                  </tr>
                )
              })}
              {!list.entries.length && <tr><td colSpan={4} className="mu">{partial ? 'Nothing but system files here' : 'Empty folder'}</td></tr>}
            </tbody></table></div>
            {list.more && <p className="pad mu sm">Only 2,000 entries are shown. The download has them all.</p>}
          </>}
          <p className="pad mu sm">Look and download only. Private keys, password hashes and the panel's own data stay closed. A download can have up to 10 GB in it.{partial && " Ubuntu's own folders aren't shown. To open one, type its path above."}</p>
        </section>
        {file ? <View key={file + round} url={url} path={file} onLocked={() => setAsk(() => () => setRound((r) => r + 1))} onSave={() => save(url('/download', file))} /> : <section className="pn empty">Pick a file to view it.</section>}
      </div>
      {ask && <Unlock onClose={() => setAsk(null)} onDone={() => { setAsk(null); ask() }} />}
    </>
  )
}

function Unlock({ onClose, onDone }: { onClose: () => void; onDone: () => void }) {
  const [code, setCode] = useState('')
  const act = useAction()
  return (
    <Modal title="See what is in files" onClose={onClose}>
      <form className="col" onSubmit={(e) => { e.preventDefault(); act.run(async () => { await post('/elevate', { code }); onDone() }) }}>
        <span className="mu">There can be passwords in any file, so opening and downloading them takes a code. It holds for 5 minutes. The activity log keeps which files were opened.</span>
        <Code2FA value={code} set={setCode} /><Err text={act.error} />
        <div><button className="btn pri" disabled={act.busy}>Continue</button></div>
      </form>
    </Modal>
  )
}

function View({ url, path, onLocked, onSave }: { url: (what: string, path: string) => string; path: string; onLocked: () => void; onSave: () => void }) {
  const [c, setC] = useState<Chunk | null>(null)
  const [error, setError] = useState('')
  const read = url('/read', path)
  useEffect(() => {
    let stale = false
    get<Chunk>(read).then(async (f) => {
      // Big files, usually logs, open at the end.
      if (!f.sum && f.size > 0) f = await get<Chunk>(`${read}&offset=${-LAST}`)
      if (!stale) setC(f)
    }).catch((e) => { if (stale) return; setError(e.message); if (locked(e)) onLocked() })
    return () => { stale = true }
  }, [read])
  const { text, binary } = useMemo(() => {
    const b = Uint8Array.from(atob(c?.data ?? ''), (x) => x.charCodeAt(0))
    try { return { text: new TextDecoder('utf-8', { fatal: !!c?.sum }).decode(b), binary: b.includes(0) } } catch { return { text: '', binary: true } }
  }, [c])
  if (!c) return <section className="pn"><Loading error={error} /></section>
  return (
    <section className="pn">
      <header><h2 className="mono wrap">{path.split('/').at(-1)}</h2><button className="btn sm" onClick={onSave}>Download</button></header>
      {!c.sum && <p className="mu sm pad" style={{ paddingBlock: 10 }}>Showing the last 512 KB of {bytes(c.size)}.</p>}
      {binary ? <div className="empty">This isn't a text file. Download it to look inside.</div>
        : c.offset ? <div className="code" tabIndex={0} aria-label={`Contents of ${path}`}><span /><pre>{text}</pre></div>
        : <Suspense fallback={<Loading error="" />}><Editor path={path} text={text} /></Suspense>}
      <div className="line mu sm"><span>{bytes(c.size)} · mode {c.mode} · read only</span></div>
    </section>
  )
}
