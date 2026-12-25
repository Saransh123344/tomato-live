import { useCallback, useEffect, useState } from 'react'
import { apiFetch, formatRupees } from '../api'
import type { Order, RiderOffer, UserSession } from '../api'

export function RiderView({ session }: { session: UserSession }) {
  const [online, setOnline] = useState(true)
  const [lat, setLat] = useState(28.615)
  const [lng, setLng] = useState(77.21)
  const [offers, setOffers] = useState<RiderOffer[]>([])
  const [orders, setOrders] = useState<Order[]>([])
  const [error, setError] = useState('')
  const [lastPing, setLastPing] = useState('')

  const pingLocation = useCallback(
    async (nextLat: number, nextLng: number) => {
      try {
        await apiFetch(
          `/api/riders/${session.id}/location`,
          { method: 'POST', body: JSON.stringify({ lat: nextLat, lng: nextLng }) },
          session.token
        )
        setLastPing(`${nextLat.toFixed(4)}, ${nextLng.toFixed(4)} @ ${new Date().toLocaleTimeString()}`)
      } catch (e) {
        setError((e as Error).message)
      }
    },
    [session.id, session.token]
  )

  const refresh = useCallback(async () => {
    try {
      const [offData, ordData] = await Promise.all([
        apiFetch<{ offers: RiderOffer[] }>(`/api/riders/${session.id}/offers`, {}, session.token),
        apiFetch<{ orders: Order[] }>('/api/orders', {}, session.token),
      ])
      setOffers(offData.offers || [])
      setOrders(ordData.orders || [])
    } catch (e) {
      setError((e as Error).message)
    }
  }, [session.id, session.token])

  useEffect(() => {
    void refresh()
    const poll = setInterval(() => void refresh(), 2500)
    return () => clearInterval(poll)
  }, [refresh])

  useEffect(() => {
    if (!online) return
    void pingLocation(lat, lng)
    const beacon = setInterval(() => void pingLocation(lat, lng), 8000)
    return () => clearInterval(beacon)
  }, [online, lat, lng, pingLocation])

  async function acceptOffer(offerId: string) {
    setError('')
    try {
      await apiFetch(`/api/riders/${session.id}/offers/${offerId}/accept`, { method: 'POST' }, session.token)
      await refresh()
    } catch (e) {
      setError((e as Error).message)
    }
  }

  async function updateStatus(orderId: string, status: string) {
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
    }
  }

  async function moveToward(order: Order) {
    const nextLat = lat + (order.drop_lat - lat) * 0.35
    const nextLng = lng + (order.drop_lng - lng) * 0.35
    setLat(nextLat)
    setLng(nextLng)
    await pingLocation(nextLat, nextLng)
  }

  return (
    <div className="grid-2">
      <div className="stack">
        <section className="card">
          <div className="row-between">
            <h2>GPS Beacon</h2>
            <button className={online ? 'btn-primary' : 'btn-ghost'} onClick={() => setOnline((v) => !v)}>
              {online ? 'Online (Pinging)' : 'Offline'}
            </button>
          </div>
          {error && <p className="alert">{error}</p>}
          <div className="row" style={{ marginTop: 10 }}>
            <label className="grow">
              Lat
              <input type="number" step="0.0005" value={lat} onChange={(e) => setLat(Number(e.target.value))} />
            </label>
            <label className="grow">
              Lng
              <input type="number" step="0.0005" value={lng} onChange={(e) => setLng(Number(e.target.value))} />
            </label>
          </div>
          <div className="row-between" style={{ marginTop: 10 }}>
            <span className="small muted">{lastPing ? `Last ping: ${lastPing}` : 'Not pinged yet'}</span>
            <button className="btn-ghost" onClick={() => void pingLocation(lat, lng)}>
              Send GPS Ping
            </button>
          </div>
        </section>

        <section className="card">
          <h2>Incoming Dispatch Offers</h2>
          {offers.length === 0 ? (
            <p className="muted">Waiting for nearby READY orders…</p>
          ) : (
            <div className="stack-sm">
              {offers.map((of) => (
                <div key={of.offer_id} className="subcard row-between">
                  <div>
                    <div className="mono small">Order {of.order_id.slice(0, 16)}…</div>
                    <div className="small muted">Expires {new Date(of.expires_at).toLocaleTimeString()}</div>
                  </div>
                  <button className="btn-primary" onClick={() => void acceptOffer(of.offer_id)}>
                    Accept Offer
                  </button>
                </div>
              ))}
            </div>
          )}
        </section>
      </div>

      <section className="card">
        <h2>Assigned Deliveries</h2>
        {orders.length === 0 ? (
          <p className="muted">No active deliveries assigned.</p>
        ) : (
          <div className="stack-sm">
            {orders.map((o) => (
              <div key={o.id} className="subcard">
                <div className="row-between">
                  <span className="mono small">{o.id.slice(0, 18)}…</span>
                  <span className={`pill status-${o.status.toLowerCase()}`}>{o.status}</span>
                </div>
                <div className="small muted" style={{ margin: '6px 0' }}>
                  Drop: {o.drop_lat.toFixed(4)}, {o.drop_lng.toFixed(4)} · {formatRupees(o.total)}
                </div>
                <div className="row wrap">
                  {o.status === 'READY' && (
                    <button className="btn-primary" onClick={() => void updateStatus(o.id, 'PICKED_UP')}>
                      Mark Picked Up
                    </button>
                  )}
                  {o.status === 'PICKED_UP' && (
                    <>
                      <button className="btn-ghost" onClick={() => void moveToward(o)}>
                        Step Toward Drop (GPS)
                      </button>
                      <button className="btn-primary" onClick={() => void updateStatus(o.id, 'DELIVERED')}>
                        Mark Delivered
                      </button>
                    </>
                  )}
                </div>
              </div>
            ))}
          </div>
        )}
      </section>
    </div>
  )
}
