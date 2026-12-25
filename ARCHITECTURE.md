# Tomato Live — System Architecture

## 1. High-Level Diagram

```text
                        ┌───────────────────────────────┐
                        │   Clients / Eval Simulator    │
                        │  (React+Leaflet UI / Scripts) │
                        └───────────────┬───────────────┘
                                        │ HTTPS (TLS via Let's Encrypt)
                                        ▼
                        ┌───────────────────────────────┐
                        │     Caddy Reverse Proxy       │
                        │   (52.184.82.94.sslip.io)     │
                        └───────────────┬───────────────┘
                                        │ HTTP :8080
                                        ▼
┌───────────────────────────────────────────────────────────────────────────────┐
│                         Go Backend (cmd/server)                               │
│                                                                               │
│  ┌─────────────┐  ┌──────────────┐  ┌────────────────┐  ┌──────────────────┐  │
│  │ Auth & RBAC │  │  Rate Limit  │  │ Orders & State │  │ Payment Webhook  │  │
│  │ (JWT + Eval)│  │ (Redis Lua)  │  │  (Idempotency) │  │  (HMAC-SHA256)   │  │
│  └──────┬──────┘  └──────┬───────┘  └───────┬────────┘  └────────┬─────────┘  │
│         │                │                  │                    │            │
│  ┌──────▼──────┐  ┌──────▼───────┐  ┌───────▼────────┐  ┌────────▼─────────┐  │
│  │  Location   │  │   Dispatch   │  │  Realtime Hub  │  │   AI Support &   │  │
│  │  Service &  │  │ Worker Pool  │  │  (SSE Broker   │  │ Delay Classifier │  │
│  │ 60s Sweeper │  │ (4 workers)  │  │  + ETA Calc)   │  │ (Tool-Calling)   │  │
│  └──────┬──────┘  └──────┬───────┘  └───────┬────────┘  └────────┬─────────┘  │
└─────────┼────────────────┼──────────────────┼────────────────────┼────────────┘
          │                │                  │                    │
          ▼                ▼                  │                    ▼
┌──────────────────┐ ┌────────────────────────┴──┐       ┌──────────────────┐
│  Redis 7         │ │      PostgreSQL 16        │       │   LLM Provider   │
│  - riders:geo    │ │  - users / restaurants    │       │  (OpenRouter +   │
│  - rider:hb:*    │ │  - riders (load/capacity) │       │   Deterministic  │
│  - rl:* counters │ │  - orders / order_events  │       │    Fallback)     │
└──────────────────┘ │  - offers / jobs queue    │       └──────────────────┘
                     │  - idempotency_keys       │
                     │  - payment_events         │
                     └───────────────────────────┘
```

---

## 2. Data Model

### PostgreSQL (Source of Truth)
- **`users`**: `id`, `email`, `password_hash`, `name`, `role` (`customer|restaurant|rider|admin`), `default_lat`, `default_lng`.
- **`restaurants` & `menu_items`**: restaurant coordinates, `prep_time_sec`, and priced menu items (`price_paise`).
- **`riders`**: `user_id` (PK), `capacity` (default `2`), `load` (active + reserved offers, enforced `0 <= load <= capacity`).
- **`orders`**: `id`, `customer_id`, `restaurant_id`, `rider_id` (nullable), `status`, `total_paise`, `items` (JSONB), `paid_at`, `drop_lat`, `drop_lng`, timestamps.
- **`order_events`**: append-only audit timeline (`order_id`, `from_status`, `to_status`, `actor_id`, `actor_role`, `created_at`) powering AI support explanations.
- **`idempotency_keys`**: `(user_id, idem_key)` PK, `request_hash` (SHA-256 of canonical body), `order_id`.
- **`payment_events`**: `event_id` PK (guarantees webhook idempotency), `order_id`, `amount_paise`.
- **`offers`**: `id`, `order_id`, `rider_id`, `status` (`PENDING|ACCEPTED|EXPIRED`), `expires_at`.
- **`jobs`**: durable async queue (`id`, `kind` = `dispatch|expire_offer`, `order_id`, `payload`, `status`, `run_at`, `attempts`).

### Redis (Hot Ephemeral State)
- **`riders:geo`** (GEO sorted set): live `(lng, lat)` coordinates for online riders (`O(log N)` writes and radius queries).
- **`rider:hb:{rider_id}`** (String with `60s` TTL): heartbeat key refreshed on every GPS ping; missing keys signal offline riders.
- **`rl:{bucket}:{identity}`** (Counter with `PEXPIRE`): atomic Lua rate-limit windows.

---

## 3. Core Engineering Decisions & Trade-Offs

### Preventing Double Assignment & Over-Capacity Under Concurrency
1. **Asynchronous Worker Isolation:** Transitioning an order to `READY` inserts a `dispatch` row into `jobs` inside the same database transaction. Four background workers claim jobs using `SELECT ... FROM jobs WHERE status = 'PENDING' AND run_at <= now() ORDER BY run_at ASC, id ASC FOR UPDATE SKIP LOCKED LIMIT 1`, eliminating duplicate job execution across workers.
2. **Strict Lock Ordering (`orders → offers → riders`):** Every transaction that mutates dispatch state (`handleDispatch`, `handleExpireOffer`, and `AcceptOfferCore`) locks the `orders` row first (`FOR UPDATE`), then `offers`, then `riders`. This makes deadlocks structurally impossible.
3. **Atomic Capacity Reservation at Offer Time:** Before inserting a `PENDING` offer, the worker executes:
   ```sql
   UPDATE riders SET load = load + 1
   WHERE user_id = $1 AND load < capacity
   RETURNING user_id
   ```
   A rider's slot is reserved at offer creation and only released when the offer expires or the order reaches `DELIVERED`/`CANCELLED`, guaranteeing a rider can never exceed capacity even if multiple offers are accepted concurrently.

### Handling Late Acceptance After the 30-Second Timeout
- Every offer schedules an `expire_offer` job at `expires_at = now() + 30s`.
- If a rider calls `POST /api/riders/:id/offers/:offerId/accept` **after** `expires_at`—even before the background expiry worker runs—`AcceptOfferCore` checks `time.Now().UTC().After(expiresAt)` while holding the `orders` and `offers` locks.
- It atomically marks the offer `EXPIRED`, decrements `riders.load`, enqueues a fresh `dispatch` job for the next nearest rider, commits, and returns `409 OFFER_EXPIRED`.
- Re-accepting an already-accepted offer by the same rider is idempotent (`200 OK`).

### Scaling High-Frequency Rider Location Writes
- Riders ping every ~5 seconds. Writing GPS pings to PostgreSQL would create heavy MVCC/WAL churn and lock contention on `riders`.
- Instead, `POST /api/riders/:id/location` writes exclusively to Redis (`GEOADD riders:geo` + `SET rider:hb:<id> 1 EX 60`), which handles tens of thousands of `O(log N)` writes per second in memory, and fans out updates to subscribed SSE streams in-process.
- A background sweeper periodically checks `riders:geo` members against their heartbeat keys and runs `ZREM` on any rider silent for >60 seconds; `NearestRiders` also filters out stale members on read.

### Surge-Aware Assignment & 2-Order Route Batching
- Before selecting a rider, `handleDispatch` computes the live `pending_ready_orders / available_riders` ratio (`GetSurgeStatus`).
- Candidates with `load = 1` and `capacity >= 2` are checked against their active order legs: if the new restaurant is within `1.5 km` and the new drop-off is within `3.0 km`, they qualify for route batching.
- Under normal load, idle riders are slightly preferred (`dist` vs `dist + 0.25 km`); under surge (`>= 1.25×`), search radius expands (`10 km → 20 km`) and route-compatible batched riders receive a `0.6×` distance weight to maximize fleet throughput without starving nearby orders.

### Rate Limiting Without Breaking Evaluation Simulators
- Unauthenticated auth endpoints (`/api/auth/login`, `/api/auth/register`) are rate-limited per client IP (`60 req/min`).
- Authenticated API endpoints are rate-limited **per authenticated `user_id`** (`180 req/min`), and `/api/eval/actors` is exempted—preventing a single-IP load test of 100 riders and 300 orders from tripping false `429` errors while still enforcing abuse protection per actor.

### Grounded AI Support
- `POST /api/support/ask` verifies order ownership first (returning `403 FORBIDDEN` for cross-customer queries) and pins all tool invocations (`get_order`, `get_order_timeline`, `get_eta`) to the verified `order_id` server-side so prompt injection cannot pivot to another user's order.
- If the LLM hits the tool-call turn cap, a final tool-less synthesis turn forces a grounded response; if the upstream LLM is unavailable, a deterministic rule-based synthesizer responds using the exact same live tool outputs.

### Trade-Offs & Next Steps
- **Single-node SSE Hub:** In-memory fan-out works cleanly on one Go instance; horizontal scaling across multiple API replicas would swap the local hub for Redis Pub/Sub (`order:events:<id>`).
- **Straight-line Haversine ETA:** Fast and zero-dependency; production routing would plug in OSRM/Valhalla road-network travel times.
- **Postgres Job Queue:** Keeps transactional consistency between `orders` and `jobs` without dual-write failure modes; at >10× scale, this can move to a transactional outbox feeding Kafka/NATS.
