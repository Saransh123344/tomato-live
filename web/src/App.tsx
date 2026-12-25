import { useState } from 'react'
import { apiFetch, hydrateSession, loadSession, saveSession } from './api'
import type { Role, UserSession } from './api'
import { CustomerView } from './components/CustomerView'
import { KitchenView } from './components/KitchenView'
import { OpsView } from './components/OpsView'
import { RiderView } from './components/RiderView'

const DEMO_ACCOUNTS: Array<{ label: string; email: string; role: Role }> = [
  { label: 'Customer (Bob)', email: 'customer@tomato.live', role: 'customer' },
  { label: 'Kitchen (Brick Oven)', email: 'restaurant@tomato.live', role: 'restaurant' },
  { label: 'Rider (Turbo Tim)', email: 'rider@tomato.live', role: 'rider' },
  { label: 'Ops Admin', email: 'admin@tomato.live', role: 'admin' },
]

export default function App() {
  const [session, setSession] = useState<UserSession | null>(() => loadSession())
  const [mode, setMode] = useState<'login' | 'register'>('login')
  const [email, setEmail] = useState('customer@tomato.live')
  const [password, setPassword] = useState('demo1234')
  const [name, setName] = useState('')
  const [role, setRole] = useState<Role>('customer')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')

  async function loginWith(loginEmail: string, loginPassword: string) {
    setBusy(true)
    setError('')
    try {
      const data = await apiFetch<{ token: string }>('/api/auth/login', {
        method: 'POST',
        body: JSON.stringify({ email: loginEmail, password: loginPassword }),
      })
      const next = await hydrateSession(data.token, loginEmail)
      saveSession(next)
      setSession(next)
    } catch (e) {
      setError((e as Error).message)
    } finally {
      setBusy(false)
    }
  }

  async function handleSubmit(e: React.FormEvent) {
    e.preventDefault()
    if (mode === 'login') {
      await loginWith(email, password)
      return
    }
    setBusy(true)
    setError('')
    try {
      const data = await apiFetch<{ token: string }>('/api/auth/register', {
        method: 'POST',
        body: JSON.stringify({ email, password, name: name || email.split('@')[0], role }),
      })
      const next = await hydrateSession(data.token, email)
      saveSession(next)
      setSession(next)
    } catch (e) {
      setError((e as Error).message)
    } finally {
      setBusy(false)
    }
  }

  function logout() {
    saveSession(null)
    setSession(null)
  }

  if (!session) {
    return (
      <main className="auth-shell">
        <div className="card auth-card">
          <div className="brand-row">
            <span className="brand-dot" />
            <h1>Tomato Live</h1>
          </div>
          <p className="muted small">
            Real-time dispatch, SSE tracking & grounded AI support. Open multiple tabs to test Customer, Kitchen, and Rider simultaneously.
          </p>

          <div className="demo-grid">
            {DEMO_ACCOUNTS.map((acc) => (
              <button
                key={acc.email}
                className="btn-demo"
                disabled={busy}
                onClick={() => void loginWith(acc.email, 'demo1234')}
              >
                {acc.label}
              </button>
            ))}
          </div>

          <div className="divider">or sign in / register</div>
          {error && <p className="alert">{error}</p>}

          <form onSubmit={handleSubmit} className="stack-sm">
            {mode === 'register' && (
              <>
                <label>
                  Name
                  <input value={name} onChange={(e) => setName(e.target.value)} required />
                </label>
                <label>
                  Role
                  <select value={role} onChange={(e) => setRole(e.target.value as Role)}>
                    <option value="customer">Customer</option>
                    <option value="restaurant">Restaurant</option>
                    <option value="rider">Rider</option>
                  </select>
                </label>
              </>
            )}
            <label>
              Email
              <input type="email" value={email} onChange={(e) => setEmail(e.target.value)} required />
            </label>
            <label>
              Password
              <input type="password" value={password} onChange={(e) => setPassword(e.target.value)} required />
            </label>
            <button type="submit" className="btn-primary" disabled={busy}>
              {busy ? 'Please wait...' : mode === 'login' ? 'Sign In' : 'Create Account'}
            </button>
          </form>

          <button
            className="btn-link"
            onClick={() => setMode((m) => (m === 'login' ? 'register' : 'login'))}
          >
            {mode === 'login' ? 'Need an account? Register' : 'Already have an account? Sign in'}
          </button>
        </div>
      </main>
    )
  }

  return (
    <div className="app-shell">
      <header className="topbar">
        <div className="brand-row">
          <span className="brand-dot" />
          <strong>Tomato Live</strong>
          <span className="pill accent">{session.role.toUpperCase()}</span>
        </div>
        <div className="row">
          <a className="small muted" href="/docs" target="_blank" rel="noreferrer">
            API Docs
          </a>
          <span className="small muted">{session.name}</span>
          <button className="btn-ghost" onClick={logout}>
            Switch Role
          </button>
        </div>
      </header>

      <main className="content">
        {session.role === 'customer' && <CustomerView session={session} />}
        {session.role === 'restaurant' && <KitchenView session={session} />}
        {session.role === 'rider' && <RiderView session={session} />}
        {session.role === 'admin' && <OpsView session={session} />}
      </main>
    </div>
  )
}
