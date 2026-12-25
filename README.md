# Tomato Live — Order Dispatch & Live Tracking Backend

Real-time food delivery dispatch, live SSE tracking, HMAC-verified payments, and grounded AI order support built in Go, PostgreSQL, Redis, and React/Leaflet.

- **Live App:** https://52.184.82.94.sslip.io
- **OpenAPI / Swagger UI:** https://52.184.82.94.sslip.io/docs
- **OpenAPI Spec:** https://52.184.82.94.sslip.io/openapi.yaml
- **Health Check:** https://52.184.82.94.sslip.io/healthz

---

## Feature Status

| Requirement | Status | Implementation Highlights |
| :--- | :---: | :--- |
| **M1 — Auth & RBAC** | Done | JWT auth (`customer`, `restaurant`, `rider`, `admin`), input validation, unified `{"error": {"code", "message", "details"}}` schema, OpenAPI at `/docs`. |
| **M2 — State Machine & Idempotency** | Done | Strict `PLACED → ACCEPTED → READY → PICKED_UP → DELIVERED` (plus `CANCELLED` rules); `Idempotency-Key` SHA-256 request-hash validation (`409` on payload mismatch). |
| **M3 — Rider Location Store** | Done | High-frequency GPS writes into Redis `GEOADD` + 60s TTL heartbeat keys; background sweeper evicts silent riders after 60s. |
| **M4 — Async Concurrent Dispatch** | Done | PostgreSQL `FOR UPDATE SKIP LOCKED` worker pool (never inside HTTP requests), 30s offer TTL, strict lock order (`orders → offers → riders`), atomic capacity reservation (`load < capacity`). |
| **M5 — Live Tracking & ETA** | Done | Real-time SSE at `GET /api/orders/:id/track?token=<jwt>` streaming initial snapshot, status updates, live rider coordinates, and dynamically decreasing ETA. |
| **M6 — Payment Webhooks** | Done | `POST /api/payments/webhook` verifies `X-Signature: t=<ts>,v1=<hmac_sha256>` with constant-time compare, deduplicates by `event_id`, and gates `PLACED → ACCEPTED` on `paid_at`. |
| **M7 — Grounded AI Support & Ops** | Done | `POST /api/support/ask` calls `get_order`, `get_order_timeline`, and `get_eta` pinned to the verified `order_id` (cross-customer blocked with `403`); `GET /api/ops/delays` classifies active delays. |
| **G1 — Concurrency Race Tests** | Done | `go test -race ./internal/dispatch/...` covering parallel accept races, capacity limits, and timeout expiry. |
| **G2 — Load Simulator** | Done | `scripts/simulate.mjs` drives 200+ orders and 100 moving riders concurrently. |
| **Bonus — 2-Order Route Batching** | Done | Riders with `load = 1, capacity >= 2` are matched to a second order when restaurant distance ≤ 1.5 km and drop corridor ≤ 3.0 km. |
| **Bonus — Surge-Aware Assignment** | Done | Real-time demand/supply ratio (`GET /api/ops/surge`) widens search radius (`10 km → 20 km`) and prioritizes route-compatible batching (`0.6×` distance weight) when `surge >= 1.25×`. |
| **Bonus — Rate Limiting** | Done | Atomic Redis Lua fixed-window limiter (`PerIP` on `/api/auth/*`, `PerUser` on `/api/*`, `/api/eval/actors` exempt) returning `429 RATE_LIMITED` + `X-RateLimit-*` + `Retry-After`. |

---

## Demo Logins (Live UI)

Open https://52.184.82.94.sslip.io in separate tabs (session is stored per tab in `sessionStorage`) to test Customer, Kitchen, Rider, and Ops simultaneously:

| Role | Email | Password |
| :--- | :--- | :--- |
| **Customer** | `customer@tomato.live` | `demo1234` |
| **Restaurant (Kitchen)** | `restaurant@tomato.live` | `demo1234` |
| **Rider** | `rider@tomato.live` | `demo1234` |
| **Ops Admin** | `admin@tomato.live` | `demo1234` |

---

## Realtime Tracking Protocol (SSE)

- **Endpoint:** `GET /api/orders/{id}/track?token=<jwt>` (also accepts `Authorization: Bearer <jwt>`)
- **Events:**
  - `snapshot`: initial order status, restaurant/drop/rider coordinates, and ETA in seconds.
  - `status_update`: pushed on order state transitions and rider assignment.
  - `location_update`: pushed on every rider GPS ping with updated `lat`, `lng`, and recomputed `eta_seconds`.

---

## Local Setup

### Prerequisites
- Go 1.23+, Node.js 20+, Docker & Docker Compose

### 1. Configure Environment
Copy `.env.example` to `.env` and fill in values (never commit `.env`):

```env
PORT=8080
DATABASE_URL=postgres://tomato:tomato_dev_pass@127.0.0.1:5433/tomato?sslmode=disable
REDIS_ADDR=127.0.0.1:6379
JWT_SECRET=change-me-in-production
WEBHOOK_SECRET=whsec_aiopen_r2_test
EVAL_ENABLED=true
LLM_BASE_URL=[https://openrouter.ai/api/v1](https://openrouter.ai/api/v1)
LLM_API_KEY=your-api-key
LLM_MODEL=openrouter/free
