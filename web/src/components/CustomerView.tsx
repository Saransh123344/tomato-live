import { useCallback, useEffect, useMemo, useState } from 'react'
import { apiFetch, formatRupees } from '../api'
import type { Order, Restaurant, SupportResponse, UserSession } from '../api'
import { LiveMap } from './LiveMap'

interface TrackingState {
  status?: string
  etaSeconds?: number
  riderLat?: number
  riderLng?: number
  restaurantLat?: number
  restaurantLng?: number
  events: string[]
}

export function CustomerView({ session }: { session: UserSession }) {
  const [restaurants, setRestaurants] = useState<Restaurant[]>([])
  const [orders, setOrders] = useState<Order[]>([])
  const [selectedRestId, setSelectedRestId] = useState('')
  const [selectedItemId, setSelectedItemId] = useState('')
  const [qty, setQty] = useState(1)
  const [dropLat, setDropLat] = useState(28.622)
  const [dropLng, setDropLng] = useState(77.216)
  const [activeOrderId, setActiveOrderId] = useState<string>('')
  const [tracking, setTracking] = useState<TrackingState>({ events: [] })
  const [question, setQuestion] = useState('Where is my order and what is the ETA?')
  const [chatHistory, setChatHistory] = useState<Array<{ q: string; res: SupportResponse }>>([])
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')

  const refresh = useCallback(async () => {
    try {
      const [rData, oData] = await Promise.all([
        apiFetch<{ restaurants: Restaurant[] }>('/api/restaurants', {}, session.token),
        apiFetch<{ orders: Order[] }>('/api/orders', {}, session.token),
      ])
      setRestaurants(rData.restaurants || [])
      setOrders(oData.orders || [])
      if (!selectedRestId && rData.restaurants?.length) {
        setSelectedRestId(rData.restaurants[0].id)
        if (rData.restaurants[0].menu?.length) {
          setSelectedItemId(rData.restaurants[0].menu[0].id)
        }
      }
      if (!activeOrderId && oData.orders?.length) {
        setActiveOrderId(oData.orders[0].id)
      }
    } catch (e) {
      setError((e as Error).message)
    }
  }, [session.token, selectedRestId, activeOrderId])

  useEffect(() => {
    void refresh()
    const timer = setInterval(() => void refresh(), 5000)
    return () => clearInterval(timer)
  }, [refresh])

  const selectedRestaurant = useMemo(
    () => restaurants.find((r) => r.id === selectedRestId),
    [restaurants, selectedRestId]
  )

  const activeOrder = useMemo(
    () => orders.find((o) => o.id === activeOrderId) ?? orders[0],
    [orders, activeOrderId]
  )

  const activeRest = useMemo(
    () => restaurants.find((r) => r.id === activeOrder?.restaurant_id),
    [restaurants, activeOrder]
  )

  useEffect(() => {
    if (!activeOrder?.id) return
    setTracking({ status: activeOrder.status, events: [] })
    const es = new EventSource(
      `/api/orders/${activeOrder.id}/track?token=${encodeURIComponent(session.token)}`
    )

    const handlePayload = (raw: string) => {
      try {
        const msg = JSON.parse(raw) as Record<string, unknown>
        const riderObj = msg.rider as { lat?: number; lng?: number } | undefined
        const lat = Number(msg.rider_lat ?? msg.lat ?? riderObj?.lat)
        const lng = Number(msg.rider_lng ?? msg.lng ?? riderObj?.lng)
        const rLat = Number(msg.restaurant_lat)
        const rLng = Number(msg.restaurant_lng)
        const eta = msg.eta_seconds !== undefined ? Number(msg.eta_seconds) : undefined
        const status = msg.status ? String(msg.status) : undefined
        const type = String(msg.type ?? 'update')

        setTracking((prev) => ({
          status: status ?? prev.status,
          etaSeconds: Number.isFinite(eta) ? eta : prev.etaSeconds,
          riderLat: Number.isFinite(lat) ? lat : prev.riderLat,
          riderLng: Number.isFinite(lng) ? lng : prev.riderLng,
          restaurantLat: Number.isFinite(rLat) ? rLat : prev.restaurantLat,
          restaurantLng: Number.isFinite(rLng) ? rLng : prev.restaurantLng,
          events: [
            `${new Date().toLocaleTimeString()} · ${type}${status ? ` (${status})` : ''}${eta !== undefined ? ` · ETA ${eta}s` : ''}`,
            ...prev.events,
          ].slice(0, 8),
        }))
      } catch {
        // ignore heartbeat comments
      }
    }

    es.onmessage = (ev) => handlePayload(ev.data)
    es.addEventListener('snapshot', (ev) => handlePayload((ev as MessageEvent).data))
    es.addEventListener('location_update', (ev) => handlePayload((ev as MessageEvent).data))
    es.addEventListener('status_update', (ev) => handlePayload((ev as MessageEvent).data))

    return () => es.close()
  }, [activeOrder?.id, session.token])

  async function placeOrder(e: React.FormEvent) {
    e.preventDefault()
    if (!selectedRestId) return
    setBusy(true)
    setError('')
    try {
      const items = selectedItemId ? [{ menu_item_id: selectedItemId, quantity: qty }] : []
      const created = await apiFetch<Order>(
        '/api/orders',
        {
          method: 'POST',
          headers: { 'Idempotency-Key': `ui-${Date.now()}-${Math.random().toString(36).slice(2, 7)}` },
          body: JSON.stringify({
            restaurant_id: selectedRestId,
            items,
            drop_lat: Number(dropLat),
            drop_lng: Number(dropLng),
          }),
        },
        session.token
      )
      setActiveOrderId(created.id)
      await refresh()
    } catch (err) {
      setError((err as Error).message)
    } finally {
      setBusy(false)
    }
  }

  async function payOrder(orderId: string) {
    setBusy(true)
    setError('')
    try {
      await apiFetch(`/api/orders/${orderId}/pay`, { method: 'POST' }, session.token)
      await refresh()
    } catch (err) {
      setError((err as Error).message)
    } finally {
      setBusy(false)
    }
  }

  async function askSupport(e: React.FormEvent) {
    e.preventDefault()
    if (!activeOrder || !question.trim()) return
    setBusy(true)
    setError('')
    try {
      const res = await apiFetch<SupportResponse>(
        '/api/support/ask',
        {
          method: 'POST',
          body: JSON.stringify({ order_id: activeOrder.id, question }),
        },
        session.token
      )
      setChatHistory((prev) => [{ q: question, res }, ...prev])
    } catch (err) {
      setError((err as Error).message)
    } finally {
      setBusy(false)
    }
  }

  const restPoint =
    tracking.restaurantLat && tracking.restaurantLng
      ? { lat: tracking.restaurantLat, lng: tracking.restaurantLng, label: activeRest?.name || 'Kitchen' }
      : activeRest
        ? { lat: activeRest.lat, lng: activeRest.lng, label: activeRest.name }
        : null

  const dropPoint = activeOrder
    ? { lat: activeOrder.drop_lat, lng: activeOrder.drop_lng, label: 'Your Drop Point' }
    : null

  const riderPoint =
    tracking.riderLat && tracking.riderLng
      ? { lat: tracking.riderLat, lng: tracking.riderLng, label: 'Assigned Rider' }
      : null

  return (
    <div className="grid-2">
      <div className="stack">
        <section className="card">
          <h2>Place an Order</h2>
          {error && <p className="alert">{error}</p>}
          <form onSubmit={placeOrder} className="stack-sm">
            <label>
              Restaurant
              <select
                value={selectedRestId}
                onChange={(e) => {
                  const id = e.target.value
                  setSelectedRestId(id)
                  const r = restaurants.find((x) => x.id === id)
                  setSelectedItemId(r?.menu?.[0]?.id ?? '')
                }}
              >
                {restaurants.map((r) => (
                  <option key={r.id} value={r.id}>
                    {r.name}
                  </option>
                ))}
              </select>
            </label>

            {selectedRestaurant && selectedRestaurant.menu.length > 0 && (
              <div className="row">
                <label className="grow">
                  Menu Item
                  <select value={selectedItemId} onChange={(e) => setSelectedItemId(e.target.value)}>
                    {selectedRestaurant.menu.map((m) => (
                      <option key={m.id} value={m.id}>
                        {m.name} ({formatRupees(m.price_paise)})
                      </option>
                    ))}
                  </select>
                </label>
                <label style={{ width: 84 }}>
                  Qty
                  <input
                    type="number"
                    min={1}
                    max={10}
                    value={qty}
                    onChange={(e) => setQty(Number(e.target.value))}
                  />
                </label>
              </div>
            )}

            <div className="row">
              <label className="grow">
                Drop Lat
                <input
                  type="number"
                  step="0.0001"
                  value={dropLat}
                  onChange={(e) => setDropLat(Number(e.target.value))}
                />
              </label>
              <label className="grow">
                Drop Lng
                <input
                  type="number"
                  step="0.0001"
                  value={dropLng}
                  onChange={(e) => setDropLng(Number(e.target.value))}
                />
              </label>
            </div>

            <button type="submit" className="btn-primary" disabled={busy || !selectedRestId}>
              {busy ? 'Placing...' : 'Place Order'}
            </button>
          </form>
        </section>

        <section className="card">
          <div className="row-between">
            <h2>Your Orders</h2>
            <button className="btn-ghost" onClick={() => void refresh()}>
              Refresh
            </button>
          </div>
          {orders.length === 0 ? (
            <p className="muted">No orders yet.</p>
          ) : (
            <div className="list">
              {orders.map((o) => (
                <button
                  key={o.id}
                  className={`list-item ${activeOrder?.id === o.id ? 'active' : ''}`}
                  onClick={() => setActiveOrderId(o.id)}
                >
                  <div>
                    <div className="mono">{o.id.slice(0, 18)}…</div>
                    <div className="muted small">
                      {formatRupees(o.total)} · {new Date(o.created_at).toLocaleTimeString()}
                    </div>
                  </div>
                  <span className={`pill status-${o.status.toLowerCase()}`}>{o.status}</span>
                </button>
              ))}
            </div>
          )}
        </section>
      </div>

      <div className="stack">
        <section className="card">
          <div className="row-between">
            <h2>Live Tracking (SSE)</h2>
            {activeOrder && (
              <div className="row">
                {activeOrder.status === 'PLACED' && !activeOrder.paid_at && (
                  <button
                    className="btn-primary"
                    disabled={busy}
                    onClick={() => void payOrder(activeOrder.id)}
                  >
                    Pay {formatRupees(activeOrder.total)}
                  </button>
                )}
                {activeOrder.paid_at && <span className="pill">PAID</span>}
                <span className={`pill status-${(tracking.status ?? activeOrder.status).toLowerCase()}`}>
                  {tracking.status ?? activeOrder.status}
                </span>
                {tracking.etaSeconds !== undefined && (
                  <span className="pill accent">ETA {tracking.etaSeconds}s</span>
                )}
              </div>
            )}
          </div>

          <LiveMap restaurant={restPoint} drop={dropPoint} rider={riderPoint} />

          {tracking.events.length > 0 && (
            <div className="feed">
              {tracking.events.map((ev, i) => (
                <div key={i} className="mono small muted">
                  {ev}
                </div>
              ))}
            </div>
          )}
        </section>

        <section className="card">
          <h2>AI Order Support</h2>
          <form onSubmit={askSupport} className="row">
            <input
              className="grow"
              value={question}
              onChange={(e) => setQuestion(e.target.value)}
              placeholder="Ask about ETA, status, or delays..."
            />
            <button type="submit" className="btn-primary" disabled={busy || !activeOrder}>
              Ask AI
            </button>
          </form>

          <div className="stack-sm" style={{ marginTop: 12 }}>
            {chatHistory.map((item, idx) => (
              <div key={idx} className="chat-bubble">
                <div className="small muted">You: {item.q}</div>
                <p style={{ margin: '6px 0' }}>{item.res.answer}</p>
                <div className="row wrap">
                  {item.res.source && <span className="pill accent">source: {item.res.source}</span>}
                  {item.res.delay_reason && <span className="pill">{item.res.delay_reason}</span>}
                  {item.res.tools_used?.map((t) => (
                    <span key={t} className="pill muted-pill">
                      {t}
                    </span>
                  ))}
                </div>
              </div>
            ))}
          </div>
        </section>
      </div>
    </div>
  )
}
