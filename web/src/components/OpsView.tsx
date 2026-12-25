import { useCallback, useEffect, useState } from 'react'
import { apiFetch } from '../api'
import type { OpsDelaysResponse, Order, UserSession } from '../api'

export function OpsView({ session }: { session: UserSession }) {
  const [delays, setDelays] = useState<OpsDelaysResponse | null>(null)
  const [orders, setOrders] = useState<Order[]>([])
  const [error, setError] = useState('')

  const refresh = useCallback(async () => {
    try {
      const [d, o] = await Promise.all([
        apiFetch<OpsDelaysResponse>('/api/ops/delays', {}, session.token),
        apiFetch<{ orders: Order[] }>('/api/orders', {}, session.token),
      ])
      setDelays(d)
      setOrders(o.orders || [])
    } catch (e) {
      setError((e as Error).message)
    }
  }, [session.token])

  useEffect(() => {
    void refresh()
    const t = setInterval(() => void refresh(), 5000)
    return () => clearInterval(t)
  }, [refresh])

  return (
    <div className="stack">
      <section className="card">
        <div className="row-between">
          <h2>Ops Delay Radar</h2>
          <button className="btn-ghost" onClick={() => void refresh()}>
            Refresh
          </button>
        </div>
        {error && <p className="alert">{error}</p>}
        <div className="row wrap" style={{ marginTop: 10 }}>
          {delays &&
            Object.entries(delays.summary || {}).map(([reason, count]) => (
              <div key={reason} className="stat-box">
                <div className="small muted">{reason}</div>
                <div className="stat-num">{count}</div>
              </div>
            ))}
        </div>
      </section>

      <section className="card">
        <h2>Recent Orders ({orders.length})</h2>
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>Order ID</th>
                <th>Status</th>
                <th>Restaurant</th>
                <th>Rider</th>
                <th>Created</th>
              </tr>
            </thead>
            <tbody>
              {orders.slice(0, 25).map((o) => (
                <tr key={o.id}>
                  <td className="mono small">{o.id.slice(0, 18)}…</td>
                  <td>
                    <span className={`pill status-${o.status.toLowerCase()}`}>{o.status}</span>
                  </td>
                  <td className="mono small">{o.restaurant_id}</td>
                  <td className="mono small">{o.rider_id ?? '—'}</td>
                  <td className="small muted">{new Date(o.created_at).toLocaleTimeString()}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      </section>
    </div>
  )
}
