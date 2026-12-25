export type Role = 'customer' | 'restaurant' | 'rider' | 'admin'

export interface UserSession {
  token: string
  id: string
  email: string
  name: string
  role: Role
}

export interface MenuItem {
  id: string
  name: string
  price_paise: number
  is_default: boolean
}

export interface Restaurant {
  id: string
  name: string
  lat: number
  lng: number
  prep_time_sec: number
  menu: MenuItem[]
}

export interface OrderItem {
  menu_item_id: string
  name: string
  price_paise: number
  quantity: number
}

export interface Order {
  id: string
  customer_id: string
  restaurant_id: string
  rider_id?: string
  status: string
  total: number
  items: OrderItem[]
  paid_at?: string
  drop_lat: number
  drop_lng: number
  created_at: string
  updated_at: string
}

export interface RiderOffer {
  offer_id: string
  order_id: string
  restaurant_id?: string
  expires_at: string
  status?: string
}

export interface SupportResponse {
  answer: string
  order_id: string
  status: string
  eta_seconds?: number
  delay_reason?: string
  delay_detail?: string
  source?: string
  tools_used?: string[]
  timeline?: Array<{ at: string; from: string | null; to: string; role: string }>
}

export interface OpsDelaysResponse {
  summary: Record<string, number>
  orders: Array<{
    order_id: string
    status?: string
    reason: string
    detail: string
  }>
}

const SESSION_KEY = 'tomato_live_session'

export function loadSession(): UserSession | null {
  try {
    const raw = sessionStorage.getItem(SESSION_KEY)
    return raw ? (JSON.parse(raw) as UserSession) : null
  } catch {
    return null
  }
}

export function saveSession(session: UserSession | null) {
  if (!session) {
    sessionStorage.removeItem(SESSION_KEY)
  } else {
    sessionStorage.setItem(SESSION_KEY, JSON.stringify(session))
  }
}

export async function apiFetch<T>(
  path: string,
  opts: RequestInit = {},
  token?: string
): Promise<T> {
  const headers = new Headers(opts.headers)
  if (!headers.has('Content-Type') && opts.body) {
    headers.set('Content-Type', 'application/json')
  }
  if (token) {
    headers.set('Authorization', `Bearer ${token}`)
  }

  const res = await fetch(path, { ...opts, headers })
  const text = await res.text()
  let data: unknown = text
  try {
    data = text ? JSON.parse(text) : {}
  } catch {
    // keep raw text
  }

  if (!res.ok) {
    const errObj = data as { error?: { message?: string; code?: string } }
    throw new Error(errObj?.error?.message || `Request failed (${res.status})`)
  }
  return data as T
}

export async function hydrateSession(token: string, fallbackEmail = ''): Promise<UserSession> {
  const me = await apiFetch<Record<string, unknown>>('/api/auth/me', {}, token)
  const userObj = (me.user as Record<string, unknown> | undefined) ?? me
  const id = String(userObj.user_id ?? userObj.id ?? userObj.sub ?? '')
  const role = String(userObj.role ?? 'customer') as Role
  const email = String(userObj.email ?? fallbackEmail)
  const name = String(userObj.name ?? email.split('@')[0] ?? role)
  return { token, id, email, name, role }
}

export function formatRupees(paise: number): string {
  return `₹${(paise / 100).toFixed(0)}`
}
