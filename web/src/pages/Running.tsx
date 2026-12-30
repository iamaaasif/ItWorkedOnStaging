import { useState } from 'react'
import { ago, api, bytes, post, useData, type Job, type RunApp, type RunSpec, type Server } from '../api'
import { Code2FA, Err, Field, LiveLog, Loading, Modal, Panel, Tone, useAction, useAdmin, useShell } from '../ui'

const level = { running: 'ok', starting: 'run', stopped: '', failed: 'er' } as const
const query = (x: RunApp) => new URLSearchParams({ runner: x.runner, home: x.home, name: x.name }).toString()

/** Apps under PM2 and services that were on the server before the panel. */
export function RunningTab({ s, watching }: { s: Server; watching: boolean }) {
  const { attempt, destroy, watch, user } = useShell()
  const admin = useAdmin()
  const base = `/servers/${s.id}/running`
  const { data, error, reload } = useData<RunApp[]>(base, ['job'])
  const [busy, setBusy] = useState('')
  const [log, setLog] = useState<RunApp | null>(null)
  const [edit, setEdit] = useState<RunApp | null>(null)
  if (!data) return <Panel title="Node.js and services"><Loading error={error} retry={reload} /></Panel>
  const viewer = user.role === 'viewer'
  const act = (x: RunApp, action: string) => { setBusy(query(x)); attempt(() => post(`${base}/action?${query(x)}`, { action }), { start: 'Started.', restart: 'Restarted.', reload: 'Reloaded.' }[action]).then(() => { setBusy(''); reload() }) }
  const update = (x: RunApp) => x.spec ? attempt(async () => watch((await post<Job>(`${base}/update?${query(x)}`)).id)) : setEdit(x)
  return (
    <>
      <Panel title="Node.js and services" side={<button className="btn sm" onClick={reload}>Look again</button>}>
        {!data.length ? <div className="empty">Nothing runs under PM2 here, and there are no services of your own.</div> : <div className="scroll"><table style={{ minWidth: 860 }}><thead><tr><th>App</th><th>State</th><th>Memory</th><th>Ports</th><th /></tr></thead><tbody>{data.map((x) => {
          const q = query(x), off = watching || viewer || !!busy
          return <tr key={q}>
            <td className="wrap"><b>{x.name}</b> <span className="mu sm">{x.runner === 'pm2' ? 'PM2' : 'systemd'}{x.user && ` as ${x.user}`}{x.count > 1 && ` · ${x.count} processes`}</span><div className="mono mu">{x.dir}</div>{x.repo && <div className="mono mu">{x.repo}{x.branch && ` · ${x.branch}`}</div>}</td>
            <td><Tone level={busy === q ? 'run' : level[x.state]}>{x.state[0].toUpperCase() + x.state.slice(1)}</Tone><div className="mu sm">{x.state === 'running' && x.since > 0 && `since ${ago(x.since)}`}{x.restarts > 0 && ` · ${x.restarts} restarts`}</div></td>
            <td className="sm">{x.memory > 0 && bytes(x.memory)}</td><td className="mono">{x.ports?.join(', ')}</td>
            <td className="end"><span className="row" style={{ justifyContent: 'flex-end' }}>
              <button className="btn sm" onClick={() => setLog(x)}>Log</button>
              {x.state === 'stopped' || x.state === 'failed' ? <button className="btn sm" disabled={off} onClick={() => act(x, 'start')}>Start</button> : <>
                {x.reload && <button className="btn sm" disabled={off} title="Takes over without a gap" onClick={() => act(x, 'reload')}>Reload</button>}
                <button className="btn sm" disabled={off} onClick={() => act(x, 'restart')}>Restart</button></>}
              {(x.spec || admin) && x.dir && <button className="btn sm" disabled={off} onClick={() => update(x)}>{x.spec ? 'Update' : 'Set up updates'}</button>}
              {admin && x.spec && <button className="btn sm" disabled={off} onClick={() => setEdit(x)}>Update settings</button>}
              {admin && x.state !== 'stopped' && <button className="btn sm dan" disabled={off} onClick={() => destroy('run.stop', `${s.id}?${q}`, reload)}>Stop…</button>}
            </span></td></tr>
        })}</tbody></table></div>}
        <p className="pad mu sm">These apps were set up without the panel and stay the way they are. {watching ? 'This server is watch-only, so you can look at them and read their logs.' : 'The panel restarts and updates them in place.'} Services that hosting software brings along aren't listed.</p>
      </Panel>
      {log && <Modal title={`Log of ${log.name}`} onClose={() => setLog(null)} wide>
        <div className="row"><span className="grow mu sm">{log.logFiles ? `${bytes(log.logBytes)} in files` : "In the server's journal"}</span>
          {!viewer && <a className="btn sm" href={`/api${base}/logs/zip?${query(log)}`} download>Download</a>}
          {admin && log.logFiles && <button className="btn sm dan" disabled={watching} onClick={() => { setLog(null); destroy('run.logs', `${s.id}?${query(log)}`, reload) }}>Empty the log…</button>}</div>
        <LiveLog url={`/api${base}/logs?${query(log)}`} />
      </Modal>}
      {edit && <Settings x={edit} base={base} onClose={() => setEdit(null)} onSaved={() => { setEdit(null); reload() }} />}
    </>
  )
}

function Settings({ x, base, onClose, onSaved }: { x: RunApp; base: string; onClose: () => void; onSaved: () => void }) {
  const { toast } = useShell()
  const [s, set] = useState<RunSpec>(x.spec ?? { dir: x.dir, commands: x.suggest, after: x.reload ? 'reload' : 'restart', health: x.ports?.length === 1 ? `http://127.0.0.1:${x.ports[0]}/` : '', healthSecs: 60 })
  const [text, setText] = useState(s.commands.join('\n'))
  const [code, setCode] = useState('')
  const act = useAction()
  const up = (p: Partial<RunSpec>) => set({ ...s, ...p })
  return (
    <Modal title={`How ${x.name} is updated`} onClose={onClose}>
      <form className="col" onSubmit={(e) => { e.preventDefault(); act.run(async () => {
        await api('PUT', `${base}?${query(x)}`, { spec: { ...s, commands: text.split('\n').map((l) => l.trim()).filter(Boolean) }, code })
        toast('Saved. Nothing on the server changed.'); onSaved()
      }) }}>
        <Field label="Folder"><input className="inp mono" required spellCheck={false} value={s.dir} onChange={(e) => up({ dir: e.target.value.trim() })} /></Field>
        <Field label="Commands" hint="One per line, run in that folder as the person who owns it. An app with its own deploy script needs only that."><textarea className="inp mono" rows={5} required spellCheck={false} value={text} onChange={(e) => setText(e.target.value)} placeholder={'git pull --ff-only\nnpm ci\nnpm run build'} /></Field>
        <Field label="Then"><select className="inp" value={s.after} onChange={(e) => up({ after: e.target.value as RunSpec['after'] })}>{x.reload && <option value="reload">Reload it, without a gap</option>}<option value="restart">Restart it</option><option value="">Nothing, a command does that</option></select></Field>
        <div className="fields">
          <Field label="Health check" hint="A local address that works once the app is ready."><input className="inp mono" spellCheck={false} value={s.health} onChange={(e) => up({ health: e.target.value.trim() })} placeholder="http://127.0.0.1:3000/" /></Field>
          <Field label="Wait for it, seconds"><input className="inp" type="number" min={5} max={900} required value={s.healthSecs} onChange={(e) => up({ healthSecs: +e.target.value })} /></Field>
        </div>
        <p className="mu sm">If a command or the check fails and the folder is a Git repository, the commit from before comes back and the commands run again with it. Database changes that a command made stay.</p>
        <Code2FA value={code} set={setCode} />
        <Err text={act.error} /><div><button className="btn pri" disabled={act.busy}>Save</button></div>
      </form>
    </Modal>
  )
}
