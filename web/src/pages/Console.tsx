import { FitAddon } from '@xterm/addon-fit'
import { Terminal } from '@xterm/xterm'
import '@xterm/xterm/css/xterm.css'
import { useEffect, useRef, useState } from 'react'
import { Tone } from '../ui'

/** A shell inside an App Platform component. */
export default function Console({ app, component }: { app: string; component: string }) {
  const box = useRef<HTMLDivElement>(null)
  const [state, setState] = useState<{ level: 'run' | 'ok' | 'wa'; text: string }>({ level: 'run', text: 'Connecting…' })
  const [round, setRound] = useState(0)
  useEffect(() => {
    const css = getComputedStyle(document.documentElement), v = (n: string) => css.getPropertyValue(n).trim()
    const term = new Terminal({ fontFamily: v('--mono'), fontSize: 13, cursorBlink: true, scrollback: 5000, theme: { background: v('--bg'), foreground: v('--fg'), cursor: v('--ac'), selectionBackground: v('--ac') + '55' } })
    const fit = new FitAddon()
    term.loadAddon(fit)
    term.open(box.current!)
    fit.fit()
    setState({ level: 'run', text: 'Connecting…' })
    const ws = new WebSocket(`${location.origin.replace(/^http/, 'ws')}/api/do/apps/${app}/console?component=${encodeURIComponent(component)}`)
    let heard = false
    const say = (m: object) => { if (ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify(m)) }
    const size = () => say({ op: 'resize', width: term.cols, height: term.rows })
    ws.onopen = () => { size(); term.focus() }
    ws.onmessage = (e) => { if (!heard) { heard = true; setState({ level: 'ok', text: 'Connected' }); size() } term.write(e.data) }
    ws.onclose = (e) => setState({ level: 'wa', text: e.reason || (heard ? 'Disconnected' : "The console couldn't be opened.") })
    term.onData((data) => say({ op: 'stdin', data }))
    term.onResize(size)
    const watch = new ResizeObserver(() => fit.fit())
    watch.observe(box.current!)
    return () => { watch.disconnect(); ws.onclose = null; ws.close(); term.dispose() }
  }, [app, component, round])
  return (
    <>
      <div className="row between"><Tone level={state.level}><span className="sm">{state.text}</span></Tone>{state.level === 'wa' && <button className="btn sm" onClick={() => setRound(round + 1)}>Connect again</button>}</div>
      <div ref={box} style={{ height: 'min(460px, 55vh)', background: 'var(--bg)', borderRadius: 8, padding: 8, overflow: 'hidden' }} />
    </>
  )
}
