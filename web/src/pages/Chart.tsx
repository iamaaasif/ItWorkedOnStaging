import { useRef, useState } from 'react'
import { bytes, pct, useData, when } from '../api'
import { Icon, Loading, Panel } from '../ui'

export interface Line { name: string; color: string; values: (number | null)[]; fill?: boolean }

/** Lines over time. Where nothing came in, the line has a gap. */
export function TimeChart({ title, at, step, from, to, lines, max, show }: { title: string; at: number[]; step: number; from: number; to: number; lines: Line[]; max: number; show: (n: number) => string }) {
  const box = useRef<HTMLDivElement>(null)
  const [hover, setHover] = useState(-1)
  const x = (t: number) => (100 * (t - from)) / (to - from || 1)
  const y = (v: number) => 100 - (100 * Math.min(v, max)) / (max || 1)
  const move = (clientX: number) => {
    const r = box.current!.getBoundingClientRect()
    const t = from + ((clientX - r.left) / r.width) * (to - from)
    let best = -1
    at.forEach((a, i) => { if (best < 0 || Math.abs(a - t) < Math.abs(at[best] - t)) best = i })
    setHover(best)
  }
  const pieces = (v: (number | null)[]) => {
    const out: [number, number][][] = []
    let last = -Infinity
    v.forEach((n, i) => {
      if (n === null) { last = -Infinity; return }
      if (at[i] - last > step * 1.5) out.push([])
      out.at(-1)!.push([x(at[i]), y(n)])
      last = at[i]
    })
    return out
  }
  const h = hover >= 0 && hover < at.length ? hover : -1
  const long = to - from > 3 * 86400
  const tick = (t: number) => new Date(t * 1000).toLocaleString(undefined, long ? { day: 'numeric', month: 'short' } : { hour: '2-digit', minute: '2-digit' })
  return (
    <figure className="chart">
      <figcaption className="row between"><b>{title}</b>
        {lines.length > 1 && <span className="row sm mu">{lines.map((l) => <span key={l.name} className="row" style={{ gap: 5 }}><i className="key" style={{ background: l.color, height: l.fill ? 8 : 2 }} />{l.name}</span>)}</span>}
      </figcaption>
      <div className="plot">
        <div className="ys sm mu" aria-hidden="true"><span>{show(max)}</span><span>{show(max / 2)}</span><span>{show(0)}</span></div>
        <div className="area" ref={box} onPointerMove={(e) => move(e.clientX)} onPointerDown={(e) => move(e.clientX)} onPointerLeave={() => setHover(-1)}>
          <svg viewBox="0 0 100 100" preserveAspectRatio="none" role="img" aria-label={`${title} over time. The table has the numbers.`}>
            {[0, 50, 100].map((g) => <line key={g} x1="0" x2="100" y1={g} y2={g} stroke="var(--bd)" vectorEffect="non-scaling-stroke" />)}
            {lines.map((l) => pieces(l.values).map((p, i) => l.fill
              ? <polygon key={l.name + i} fill={l.color} points={`${p[0][0]},100 ${p.map((q) => q.join()).join(' ')} ${p.at(-1)![0]},100`} />
              : <polyline key={l.name + i} fill="none" stroke={l.color} strokeWidth="2" strokeLinejoin="round" strokeLinecap="round" vectorEffect="non-scaling-stroke" points={(p.length > 1 ? p : [p[0], p[0]]).map((q) => q.join()).join(' ')} />))}
          </svg>
          {h >= 0 && <>
            <i className="cross" style={{ left: `${x(at[h])}%` }} />
            {lines.map((l) => { const v = l.values[h]; return v !== null && !l.fill && <i key={l.name} className="mark" style={{ left: `${x(at[h])}%`, top: `${y(v)}%`, background: l.color }} /> })}
            <div className="tip" style={x(at[h]) > 50 ? { right: `${100 - x(at[h]) + 2}%` } : { left: `${x(at[h]) + 2}%` }}>
              <span className="mu">{when(at[h])}</span>
              {lines.map((l) => <span key={l.name} className="row" style={{ gap: 6, flexWrap: 'nowrap' }}><i className="key" style={{ background: l.color, height: l.fill ? 8 : 2 }} />{lines.length > 1 && l.name}<b>{l.values[h] === null ? 'nothing' : show(l.values[h]!)}</b></span>)}
            </div>
          </>}
        </div>
      </div>
      <div className="xs sm mu" aria-hidden="true"><span>{tick(from)}</span><span>{tick((from + to) / 2)}</span><span>{tick(to)}</span></div>
    </figure>
  )
}

/** A round number that the values fit under. With size, it is round in KB or MB. */
export function roundUp(n: number, size = false): number {
  if (size && n >= 1024) return 1024 * roundUp(n / 1024, true)
  if (n <= 0) return 1
  const p = 10 ** Math.floor(Math.log10(n))
  return [1, 2, 5, 10].find((m) => m * p >= n)! * p
}

interface Point { at: number; cpu: number; cpuMax: number; mem: number; memTotal: number; disk: number; diskTotal: number; netIn: number; netOut: number }
const RANGES = [['day', '24 hours'], ['week', '7 days'], ['month', '30 days'], ['year', 'Year']] as const

export function UsageHistory({ id }: { id: string }) {
  const [range, setRange] = useState<string>('day')
  const [table, setTable] = useState(false)
  const { data, error, reload } = useData<{ from: number; to: number; step: number; points: Point[] }>(`/servers/${id}/usage?range=${range}`)
  const p = data?.points ?? []
  const base = { at: p.map((q) => q.at), step: data?.step ?? 1, from: data?.from ?? 0, to: data?.to ?? 1 }
  const net = roundUp(Math.max(1024, ...p.flatMap((q) => [q.netIn, q.netOut])), true)
  const percent = (n: number) => `${Math.round(n)}%`
  return (
    <Panel title="Usage history" side={<div className="row">{RANGES.map(([k, l]) => <button key={k} className={`btn sm ${range === k ? 'pri' : ''}`} aria-pressed={range === k} onClick={() => setRange(k)}>{l}</button>)}<button className="btn sm" aria-pressed={table} onClick={() => setTable(!table)}>{table ? 'Charts' : 'Table'}</button></div>}>
      {!data ? <Loading error={error} retry={reload} /> : !p.length ? <div className="empty">The panel notes every 5 minutes how busy the server was. The first numbers appear here soon.</div>
        : table ? <div className="scroll" style={{ maxHeight: 440 }}><table><thead><tr><th>From</th><th>CPU</th><th>CPU peak</th><th>Memory</th><th>Disk</th><th>Network in</th><th>Network out</th></tr></thead><tbody>
          {[...p].reverse().map((q) => <tr key={q.at}><td style={{ whiteSpace: 'nowrap' }}>{when(q.at)}</td><td>{percent(q.cpu)}</td><td>{percent(q.cpuMax)}</td><td>{bytes(q.mem)} ({pct(q.mem, q.memTotal)}%)</td><td>{bytes(q.disk)} ({pct(q.disk, q.diskTotal)}%)</td><td>{bytes(q.netIn)}/s</td><td>{bytes(q.netOut)}/s</td></tr>)}
        </tbody></table></div>
        : <div className="charts">
          <TimeChart title="CPU" {...base} max={100} show={percent} lines={[{ name: 'Peak', color: 'var(--c1b)', fill: true, values: p.map((q) => q.cpuMax) }, { name: 'Average', color: 'var(--c1)', values: p.map((q) => q.cpu) }]} />
          <TimeChart title="Memory" {...base} max={Math.max(...p.map((q) => q.memTotal))} show={bytes} lines={[{ name: 'Used', color: 'var(--c1)', values: p.map((q) => q.mem) }]} />
          <TimeChart title="Disk" {...base} max={Math.max(...p.map((q) => q.diskTotal))} show={bytes} lines={[{ name: 'Used', color: 'var(--c1)', values: p.map((q) => q.disk) }]} />
          <TimeChart title="Network" {...base} max={net} show={(n) => `${bytes(n)}/s`} lines={[{ name: 'In', color: 'var(--c1)', values: p.map((q) => q.netIn) }, { name: 'Out', color: 'var(--c2)', values: p.map((q) => q.netOut) }]} />
        </div>}
      {data && p.length > 0 && data.from + data.step < p[0].at && !table && <div className="pad mu sm row"><Icon name="activity" size={13} />The history starts {when(p[0].at)}.</div>}
    </Panel>
  )
}
