import { useState, type FormEvent, type ReactNode } from 'react'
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
    </Box>
  )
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
  return (
    <Box title="Turn on 2FA" text="Scan this with an authenticator app, then enter the code it shows. Every sign-in needs one." onSubmit={() => act.run(async () => { await post('/setup', f); onDone() })}>
      <div className="qr" role="img" aria-label="QR code for your authenticator app" dangerouslySetInnerHTML={{ __html: renderSVG(totp.uri, { border: 0 }) }} />
      <Field label="Can't scan? Type this key instead"><input className="inp mono" readOnly value={totp.secret} /></Field>
      <Field label="2FA code"><input className="inp mono" inputMode="numeric" autoComplete="one-time-code" placeholder="6 digits" autoFocus {...inp('code')} /></Field>
      <Err text={act.error} />
      <button className="btn pri" disabled={act.busy}>Create the owner account</button>
      <button type="button" className="btn bare" onClick={() => setTotp(null)}>Back</button>
    </Box>
  )
}
