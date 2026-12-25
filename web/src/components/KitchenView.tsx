import { useCallback, useEffect, useState } from 'react'
import { apiFetch, formatRupees } from '../api'
import type { Order, UserSession } from '../api'

export function KitchenView({ session }: { session: UserSession }) {
  const [orders, setOrders] = useState<Order[]>([])
  const [error, setError] = useState('')
  const [busyId, setBusyId] = useState('')

  const refresh = useCallback(async () => {
    try {
      const data = await apiFetch<{ orders: Order[] }>('/api/orders', {}, session.token)
      setOrders(data.orders || [])
    } catch (e) {
      setError((e as Error).message)
    }
  }, [session.token])

  useEffect(() => {
    void refresh()
    const t = setInterval(() => void refresh(), 3000)
    return () => clearInterval(t)
  }, [refresh])

  async function transition(orderId: string, status: string) {
    setBusyId(orderId)
    setError('')
    try {
      await apiFetch(
        `/api/orders/${orderId}/status`,
        { method: 'POST', body: JSON.stringify({ status }) },
        session.token
      )
      await refresh()
    } catch (e) {
      setError((e as Error).message)
    } finally {
      setBusyId('')
    }
  }

  return (
    <section className="card">
      <div className="row-between">
        <h2>Kitchen Dispatch Board</h2>
        <button className="btn-ghost" onClick={() => void refresh()}>
          Refresh
        </button>
      </div>
      {error && <p className="alert">{error}</p>}
      {orders.length === 0 ? (
        <p className="muted">No orders for this kitchen yet.</p>
      ) : (
        <div className="grid-cards">
          {orders.map((o) => (
            <div key={o.id} className="subcard">
              <div className="row-between">
                <span className="mono small">{o.id.slice(0, 16)}…</span>
                <div className="row">
                  {o.status === 'PLACED' && !o.paid_at && (
                    <span className="pill muted-pill">UNPAID</span>
                  )}
                  <span className={`pill status-${o.status.toLowerCase()}`}>{o.status}</span>
                </div>
              </div>
              <div className="small muted" style={{ margin: '6px 0' }}>
                Total: {formatRupees(o.total)} · {new Date(o.created_at).toLocaleTimeString()}
              </div>
              {o.items?.length > 0 && (
                <ul className="mini-list">
                  {o.items.map((it, i) => (
                    <li key={i}>
                      {it.quantity}× {it.name}
                    </li>
                  ))}
                </ul>
              )}
              <div className="row" style={{ marginTop: 10 }}>
                {o.status === 'PLACED' && (
                  <>
                    <button
                      className="btn-primary"
                      disabled={busyId === o.id || !o.paid_at}
                      title={!o.paid_at ? 'Waiting for customer payment' : undefined}
                      onClick={() => void transition(o.id, 'ACCEPTED')}
                    >
                      Accept
                    </button>
                    <button
                      className="btn-ghost"
                      disabled={busyId === o.id}
                      onClick={() => void transition(o.id, 'CANCELLED')}
                    >
                      Cancel
                    </button>
                  </>
                )}
                {o.status === 'ACCEPTED' && (
                  <button
                    className="btn-primary"
                    disabled={busyId === o.id}
                    onClick={() => void transition(o.id, 'READY')}
                  >
                    Mark Ready (Dispatch)
                  </button>
                )}
              </div>
            </div>
          ))}
        </div>
      )}
    </section>
  )
}
