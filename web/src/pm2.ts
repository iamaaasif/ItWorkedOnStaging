// Reads a PM2 ecosystem file without running it. Only plain values are
// understood; anything that would need running is left out and named.

type Val = string | number | boolean | null | Val[] | { [k: string]: Val } | typeof UNKNOWN
const UNKNOWN = Symbol('not a plain value')

class Reader {
  i = 0
  s: string
  constructor(s: string) { this.s = s }
  fail(): never { throw new Error(`The file can't be read near "${this.s.slice(this.i, this.i + 30).split('\n')[0]}".`) }
  space() {
    for (;;) {
      const m = /^(\s+|\/\/[^\n]*|\/\*[\s\S]*?\*\/)/.exec(this.s.slice(this.i, this.i + 5000))
      if (!m) return
      this.i += m[0].length
    }
  }
  take(c: string) { this.space(); if (this.s.startsWith(c, this.i)) { this.i += c.length; return true } return false }
  text(): string | typeof UNKNOWN {
    const q = this.s[this.i++]
    let out = '', plain = true
    while (this.i < this.s.length) {
      const c = this.s[this.i++]
      if (c === q) return plain ? out : UNKNOWN
      if (c === '\\') {
        const e = this.s[this.i++]
        if (e === 'u' && /^[0-9a-f]{4}/i.test(this.s.slice(this.i))) { out += String.fromCharCode(parseInt(this.s.slice(this.i, this.i + 4), 16)); this.i += 4 }
        else out += ({ n: '\n', t: '\t', r: '\r', '\n': '' } as Record<string, string>)[e] ?? e
      } else {
        if (q === '`' && c === '$' && this.s[this.i] === '{') plain = false
        out += c
      }
    }
    return this.fail()
  }
  /** Skips an expression up to the comma or bracket that ends it. */
  skip(): typeof UNKNOWN {
    let depth = 0
    while (this.i < this.s.length) {
      this.space()
      const c = this.s[this.i]
      if (c === '"' || c === "'" || c === '`') { this.text(); continue }
      if (depth === 0 && (c === ',' || c === '}' || c === ']' || c === ';')) return UNKNOWN
      if ('([{'.includes(c)) depth++
      if (')]}'.includes(c)) depth--
      this.i++
    }
    return UNKNOWN
  }
  value(): Val {
    this.space()
    const start = this.i, c = this.s[this.i]
    let v: Val = UNKNOWN
    if (c === '{') v = this.object()
    else if (c === '[') v = this.array()
    else if (c === '"' || c === "'" || c === '`') v = this.text()
    else {
      const m = /^(true|false|null|undefined|-?\d+(\.\d+)?)(?![\w.$])/.exec(this.s.slice(this.i, this.i + 60))
      if (m) { this.i += m[0].length; v = m[1] === 'true' ? true : m[1] === 'false' ? false : m[1] === 'null' || m[1] === 'undefined' ? null : Number(m[1]) }
    }
    this.space()
    if (this.i > start && (this.i >= this.s.length || ',}];'.includes(this.s[this.i]))) return v
    if (this.i > start && c !== undefined && this.atEnd()) return v
    this.i = start
    return this.skip()
  }
  atEnd() { return /^\s*(module|exports|export|const|let|var)\b/.test(this.s.slice(this.i, this.i + 200)) }
  array(): Val[] {
    const out: Val[] = []
    this.i++
    while (!this.take(']')) { if (this.i >= this.s.length) this.fail(); out.push(this.value()); if (!this.take(',')) { if (!this.take(']')) this.fail(); break } }
    return out
  }
  object(): { [k: string]: Val } {
    const out: { [k: string]: Val } = Object.create(null)
    this.i++
    while (!this.take('}')) {
      this.space()
      if (this.i >= this.s.length) this.fail()
      const c = this.s[this.i]
      let key: string
      if (c === '"' || c === "'") { const k = this.text(); if (k === UNKNOWN) this.fail(); key = k }
      else {
        const m = /^[\w$]+/.exec(this.s.slice(this.i, this.i + 200))
        if (!m) { this.skip(); if (!this.take(',')) { if (!this.take('}')) this.fail(); break } continue }
        key = m[0]; this.i += key.length
      }
      if (this.take(':')) out[key] = this.value()
      else { this.skip(); out[key] = UNKNOWN }
      if (!this.take(',')) { if (!this.take('}')) this.fail(); break }
    }
    return out
  }
}

export interface PM2App { name: string; start: string; memoryMB: number; env: Record<string, string>; staging: Record<string, string>; notes: string[] }

const quote = (s: string) => (/^[\w./:=@%+,-]+$/.test(s) ? s : `'${s.replaceAll("'", `'\\''`)}'`)

export function readPM2(text: string): PM2App[] {
  const m = /(module\.exports\s*=|export\s+default)\s*/.exec(text)
  const r = new Reader(m ? text.slice(m.index + m[0].length) : text)
  let v = r.value()
  if (v !== null && typeof v === 'object' && !Array.isArray(v) && v.apps !== undefined) v = v.apps
  const list = Array.isArray(v) ? v : [v]
  const apps = list.filter((a): a is { [k: string]: Val } => a !== null && typeof a === 'object' && !Array.isArray(a) && typeof a.script === 'string')
  if (!apps.length) throw new Error('No app with a script was found in there. Paste the whole ecosystem file, with plain values.')
  return apps.map((a) => {
    const notes: string[] = []
    const str = (k: string) => (typeof a[k] === 'string' ? (a[k] as string) : '')
    const list = (k: string): string => {
      const x = a[k]
      if (typeof x === 'string') return x
      if (Array.isArray(x)) return x.filter((y) => typeof y === 'string' || typeof y === 'number').map((y) => quote(String(y))).join(' ')
      return ''
    }
    const vars = (k: string) => {
      const out: Record<string, string> = {}, e = a[k]
      if (e === null || typeof e !== 'object' || Array.isArray(e)) return out
      for (const [n, x] of Object.entries(e)) {
        if (n === 'PORT' || n === 'HOST') continue
        if (typeof x === 'string' || typeof x === 'number' || typeof x === 'boolean') out[n] = String(x)
        else notes.push(`${n} isn't a plain value in the file, so add it by hand.`)
      }
      return out
    }
    const script = str('script'), args = list('args'), via = str('interpreter')
    const nodeArgs = list('node_args') || list('interpreter_args')
    let start = [quote(script), args].filter(Boolean).join(' ')
    if (!/^(npm|npx|yarn|pnpm|bun)$/.test(script) && via !== 'none') start = [via && via !== 'node' ? via : 'node', nodeArgs, start].filter(Boolean).join(' ')
    const mem = /^(\d+(?:\.\d+)?)\s*([KMG])?/i.exec(String(a.max_memory_restart ?? ''))
    let memoryMB = 512
    if (mem) memoryMB = Math.max(64, Math.round(+mem[1] * ({ K: 1 / 1024, M: 1, G: 1024 } as Record<string, number>)[(mem[2] ?? '').toUpperCase()] || +mem[1] / 1048576))
    const n = a.instances
    if (n !== undefined && n !== 1 && n !== '1') notes.push('It ran as several instances in PM2. The panel runs one process per app.')
    if (str('cwd')) notes.push(`It ran in ${str('cwd')}. Here it runs in the root of its repository.`)
    if (a.cron_restart) notes.push('Its scheduled restart was left out.')
    const env = vars('env'), staging = vars('env_staging')
    Object.assign(env, vars('env_production'))
    if ('PORT' in ((a.env ?? {}) as object)) notes.push('PORT is chosen by the panel, so the one in the file was left out.')
    const name = (str('name') || script.replace(/^.*\//, '').replace(/\.\w+$/, '')).toLowerCase().replace(/[^a-z0-9-]+/g, '-').replace(/^-+|-+$/g, '').slice(0, 28)
    return { name, start, memoryMB, env, staging: { ...env, ...staging }, notes }
  })
}
