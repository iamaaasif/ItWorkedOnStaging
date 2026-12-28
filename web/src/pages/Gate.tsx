import { useEffect, useState, type FormEvent, type ReactNode } from 'react'
import { renderSVG } from 'uqr'
import { post } from '../api'
import { Err, Field, useAction } from '../ui'

function Box({ title, text, children, onSubmit }: { title: string; text: string; children: ReactNode; onSubmit: () => void }) {
  return (
    <main className="gate">
      <form className="pn col" onSubmit={(e: FormEvent) => { e.preventDefault(); onSubmit() }}>
        <img src="/icon.svg" width="36" height="36" alt="" />
        <div className="col tight"><h1 style={{ fontSize: 20 }}>{title}</h1><p className="mu">{text}</p></div>
        {children}
      </form>
    </main>
  )
}

export function Login({ onDone }: { onDone: () => void }) {
  const [f, set] = useState({ email: '', password: '', code: '' })
  const act = useAction()
  return (
    <Box title="ItWorkedOnStaging" text="Sign in to the server panel." onSubmit={() => act.run(async () => { await post('/login', f); onDone() })}>
      <Field label="Email"><input className="inp" type="email" autoComplete="username" required autoFocus value={f.email} onChange={(e) => set({ ...f, email: e.target.value })} /></Field>
      <Field label="Password"><input className="inp" type="password" autoComplete="current-password" required value={f.password} onChange={(e) => set({ ...f, password: e.target.value })} /></Field>
      <Field label="2FA code"><input className="inp mono" inputMode="numeric" autoComplete="one-time-code" required placeholder="6 digits" value={f.code} onChange={(e) => set({ ...f, code: e.target.value })} /></Field>
      <Err text={act.error} />
      <button className="btn pri" disabled={act.busy}>{act.busy ? 'Signing in…' : 'Sign in'}</button>
      <details className="mu sm"><summary>Can't sign in?</summary><p>The owner runs <code className="mono">sudo iwos-panel reset-login</code> on the panel's server and gets a link to set a new password and 2FA. Everyone else asks the owner for a new invitation.</p></details>
    </Box>
  )
}

/** The code of a one-time link. A newer link pasted into the same tab only changes the part behind the #, so that loads the page again. */
function useLinkCode() {
  const [code] = useState(() => location.hash.slice(1))
  useEffect(() => {
    const again = () => location.reload()
    window.addEventListener('hashchange', again)
    return () => window.removeEventListener('hashchange', again)
  }, [])
  return code
}

function TwoFA({ who, code, set, act, label, onBack, onSubmit }: { who: { secret: string; uri: string }; code: string; set: (v: string) => void; act: ReturnType<typeof useAction>; label: string; onBack: () => void; onSubmit: () => Promise<void> }) {
  return (
    <Box title="Turn on 2FA" text="Scan this with an authenticator app, then enter the code it shows. Every sign-in needs one." onSubmit={() => act.run(onSubmit)}>
      <div className="qr" role="img" aria-label="QR code for your authenticator app" dangerouslySetInnerHTML={{ __html: renderSVG(who.uri, { border: 0 }) }} />
      <Field label="Can't scan? Type this key instead"><input className="inp mono" readOnly value={who.secret} /></Field>
      <Field label="2FA code"><input className="inp mono" inputMode="numeric" autoComplete="one-time-code" placeholder="6 digits" required autoFocus value={code} onChange={(e) => set(e.target.value)} /></Field>
      <Err text={act.error} />
      <button className="btn pri" disabled={act.busy}>{label}</button>
      <button type="button" className="btn bare" onClick={onBack}>Back</button>
    </Box>
  )
}

/** Where the link of iwos-panel reset-login leads. */
export function Reset({ onDone }: { onDone: () => void }) {
  const token = useLinkCode()
  const [f, set] = useState({ password: '', code: '' })
  const [who, setWho] = useState<{ email: string; secret: string; uri: string } | null>(null)
  const [scan, setScan] = useState(false)
  const act = useAction()
  useEffect(() => { act.run(async () => setWho(await post('/reset/begin', { token }))) }, [token])
  if (!who) return <Box title="Reset your login" text={act.error || 'Looking up your link…'} onSubmit={() => {}}><></></Box>
  if (!scan)
    return (
      <Box title="Reset your login" text="Choose a new password for the owner. Servers, apps and team members stay as they are." onSubmit={() => setScan(true)}>
        <Field label="Email"><input className="inp" type="email" autoComplete="username" readOnly value={who.email} /></Field>
        <Field label="New password" hint="At least 12 characters."><input className="inp" type="password" autoComplete="new-password" required minLength={12} autoFocus value={f.password} onChange={(e) => set({ ...f, password: e.target.value })} /></Field>
        <button className="btn pri">Continue</button>
      </Box>
    )
  return <TwoFA who={who} code={f.code} set={(code) => set({ ...f, code })} act={act} label="Save and sign in" onBack={() => setScan(false)} onSubmit={async () => { await post('/reset', { token, ...f }); history.replaceState(null, '', '/'); onDone() }} />
}

/** Where an invitation leads. The code is behind the #, so it's never in a log. */
export function Join({ onDone }: { onDone: () => void }) {
  const token = useLinkCode()
  const [f, set] = useState({ name: '', password: '', code: '' })
  const [who, setWho] = useState<{ email: string; role: string; secret: string; uri: string } | null>(null)
  const [scan, setScan] = useState(false)
  const act = useAction()
  useEffect(() => { act.run(async () => setWho(await post('/join/begin', { token }))) }, [token])
  if (!who) return <Box title="Join the panel" text={act.error || 'Looking up your invitation…'} onSubmit={() => {}}><></></Box>
  if (!scan)
    return (
      <Box title="Join the panel" text={`You were invited as ${who.role}.`} onSubmit={() => setScan(true)}>
        <Field label="Email"><input className="inp" type="email" autoComplete="username" readOnly value={who.email} /></Field>
        <Field label="Your name"><input className="inp" autoComplete="name" required maxLength={60} autoFocus value={f.name} onChange={(e) => set({ ...f, name: e.target.value })} /></Field>
        <Field label="Password" hint="At least 12 characters."><input className="inp" type="password" autoComplete="new-password" required minLength={12} value={f.password} onChange={(e) => set({ ...f, password: e.target.value })} /></Field>
        <button className="btn pri">Continue</button>
      </Box>
    )
  return <TwoFA who={who} code={f.code} set={(code) => set({ ...f, code })} act={act} label="Join" onBack={() => setScan(false)} onSubmit={async () => { await post('/join', { token, ...f }); history.replaceState(null, '', '/'); onDone() }} />
}

export function Setup({ onDone }: { onDone: () => void }) {
  const [f, set] = useState({ token: '', email: '', name: '', password: '', code: '' })
  const [totp, setTotp] = useState<{ secret: string; uri: string } | null>(null)
  const act = useAction()
  const inp = (k: keyof typeof f) => ({ value: f[k], onChange: (e: { target: { value: string } }) => set({ ...f, [k]: e.target.value }), required: true })
  if (!totp)
    return (
      <Box title="Set up the panel" text="This creates the owner account. It works once." onSubmit={() => act.run(async () => setTotp(await post('/setup/begin', f)))}>
        <Field label="Setup code" hint="Run sudo iwos-panel status on the panel's server to see it."><input className="inp mono" autoComplete="off" autoFocus {...inp('token')} /></Field>
        <Field label="Your name"><input className="inp" autoComplete="name" {...inp('name')} /></Field>
        <Field label="Email"><input className="inp" type="email" autoComplete="username" {...inp('email')} /></Field>
        <Field label="Password" hint="At least 12 characters."><input className="inp" type="password" autoComplete="new-password" minLength={12} {...inp('password')} /></Field>
        <Err text={act.error} />
        <button className="btn pri" disabled={act.busy}>Continue</button>
      </Box>
    )
  return <TwoFA who={totp} code={f.code} set={(code) => set({ ...f, code })} act={act} label="Create the owner account" onBack={() => setTotp(null)} onSubmit={async () => { await post('/setup', f); onDone() }} />
}
