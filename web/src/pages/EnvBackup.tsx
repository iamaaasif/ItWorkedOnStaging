import { useState } from 'react'
import { post } from '../api'
import { Code2FA, Err, Field, Modal, useAction, useShell } from '../ui'

type Place = { product: number; app: number; env: string } | { server: string; project: string }
interface File { kind: string; name: string; environment: string; at: number }

/** Env vars as an encrypted file, and back. */
export function EnvBackup({ place, readOnly, onClose, onDone }: { place: Place; readOnly?: boolean; onClose: () => void; onDone: () => void }) {
  const { toast, destroy } = useShell()
  const [mode, setMode] = useState<'save' | 'restore'>('save')
  const [pass, setPass] = useState('')
  const [again, setAgain] = useState('')
  const [code, setCode] = useState('')
  const [file, setFile] = useState<File | null>(null)
  const act = useAction()
  const pick = (m: 'save' | 'restore') => { setMode(m); setPass(''); setAgain(''); setFile(null) }
  const save = () => act.run(async () => {
    if (pass !== again) throw new Error("The two passphrases aren't the same.")
    const f = await post<File>('/env/export', { ...place, pass, code })
    const a = document.createElement('a')
    a.href = URL.createObjectURL(new Blob([JSON.stringify(f)], { type: 'application/octet-stream' }))
    a.download = `${[f.name, f.environment].filter(Boolean).join('-').replace(/[^\w.-]+/g, '-')}-${new Date(f.at * 1000).toISOString().slice(0, 10)}.iwos-env`
    a.click()
    setTimeout(() => URL.revokeObjectURL(a.href), 60000)
    toast('Downloaded. Keep the passphrase, the file is useless without it.')
    onClose()
  })
  const open = () => act.run(async () => {
    const r = await post<{ target: string }>('/env/open', { ...place, file, pass })
    onClose()
    destroy('env.restore', r.target, onDone)
  })
  const read = (f?: Blob) => act.run(async () => {
    setFile(null)
    if (!f) return
    let v: File | null = null
    try { v = f.size < 1 << 21 ? JSON.parse(await f.text()) : null } catch { /* not one of ours */ }
    if (v?.kind !== 'iwos-env-backup') throw new Error("That isn't an env var backup from this panel.")
    setFile(v)
  })
  return (
    <Modal title="Back up env vars" onClose={onClose}>
      {!readOnly && <div className="row"><button className={`btn sm${mode === 'save' ? ' pri' : ''}`} onClick={() => pick('save')}>Download</button><button className={`btn sm${mode === 'restore' ? ' pri' : ''}`} onClick={() => pick('restore')}>Restore from a file</button></div>}
      {mode === 'save' && <form className="col" onSubmit={(e) => { e.preventDefault(); save() }}>
        <span className="mu">The names and values that are saved now, in one encrypted file. It also opens in another panel. This is written to the audit log.{'app' in place && place.app > 0 && ' Shared env vars have a backup of their own, on the product.'}</span>
        <Field label="Passphrase for the file" hint="At least 12 characters. The panel doesn't keep it, so nobody can open the file without it."><input className="inp" type="password" autoComplete="new-password" required minLength={12} autoFocus value={pass} onChange={(e) => setPass(e.target.value)} /></Field>
        <Field label="Passphrase again"><input className="inp" type="password" autoComplete="new-password" required value={again} onChange={(e) => setAgain(e.target.value)} /></Field>
        <Code2FA value={code} set={setCode} />
        <Err text={act.error} />
        <div><button className="btn pri" disabled={act.busy}>Download</button></div>
      </form>}
      {mode === 'restore' && <form className="col" onSubmit={(e) => { e.preventDefault(); open() }}>
        <Field label="Backup file" hint={file ? `${[file.name, file.environment].filter(Boolean).join(', ')}, saved ${new Date(file.at * 1000).toLocaleString()}` : 'It ends in .iwos-env.'}><input className="inp" type="file" required onChange={(e) => read(e.target.files?.[0])} /></Field>
        <Field label="Passphrase of the file"><input className="inp" type="password" autoComplete="off" required value={pass} onChange={(e) => setPass(e.target.value)} /></Field>
        <span className="mu sm">Next you see which names would change, and confirm it. Nothing changes before that.</span>
        <Err text={act.error} />
        <div><button className="btn pri" disabled={act.busy || !file}>Open the file</button></div>
      </form>}
    </Modal>
  )
}
