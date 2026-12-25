import crypto from "node:crypto";

const BASE = "https://52.184.82.94.sslip.io";
const SECRET = "whsec_aiopen_r2_test";

async function req(path, opts = {}) {
  const res = await fetch(BASE + path, opts);
  const text = await res.text();
  let json;
  try { json = JSON.parse(text); } catch { json = text; }
  return { status: res.status, json };
}

function assert(cond, msg, detail) {
  if (!cond) {
    console.error(`FAIL: ${msg}`, detail ?? "");
    process.exit(1);
  }
  console.log(`PASS: ${msg}`);
}

function sign(secret, rawBody) {
  const t = Math.floor(Date.now() / 1000);
  const v1 = crypto.createHmac("sha256", secret).update(`${t}.${rawBody}`).digest("hex");
  return `t=${t},v1=${v1}`;
}

// 1. Seed eval actors
const actors = await req("/api/eval/actors", {
  method: "POST",
  headers: { "Content-Type": "application/json" },
  body: JSON.stringify({ riders: 1, restaurants: 1, customers: 1, near: { lat: 28.6139, lng: 77.2090 }, rider_capacity: 2 }),
});
assert(actors.status === 200, "eval actors created", actors);
const cust = actors.json.customers[0];
const rest = actors.json.restaurants[0];
const rider = actors.json.riders[0];

// 2. Create order (idempotent)
const idemKey = "idem-" + Date.now();
const orderBody = JSON.stringify({ restaurant_id: rest.id });
const o1 = await req("/api/orders", {
  method: "POST",
  headers: { "Content-Type": "application/json", Authorization: `Bearer ${cust.token}`, "Idempotency-Key": idemKey },
  body: orderBody,
});
assert(o1.status === 201 && o1.json.status === "PLACED" && o1.json.total > 0, "order created (PLACED)", o1);

// 3. Same Idempotency-Key + same body -> 200 same order id
const o2 = await req("/api/orders", {
  method: "POST",
  headers: { "Content-Type": "application/json", Authorization: `Bearer ${cust.token}`, "Idempotency-Key": idemKey },
  body: orderBody,
});
assert(o2.status === 200 && o2.json.id === o1.json.id, "idempotent replay returned same order", o2);

// 4. Same Idempotency-Key + different body -> 409
const o3 = await req("/api/orders", {
  method: "POST",
  headers: { "Content-Type": "application/json", Authorization: `Bearer ${cust.token}`, "Idempotency-Key": idemKey },
  body: JSON.stringify({ restaurant_id: rest.id, drop_lat: 28.7, drop_lng: 77.3 }),
});
assert(o3.status === 409 && o3.json.error?.code === "IDEMPOTENCY_CONFLICT", "idempotency payload conflict rejected (409)", o3);

// 5. Unpaid accept -> 409 PAYMENT_REQUIRED
const unpaid = await req(`/api/orders/${o1.json.id}/status`, {
  method: "POST",
  headers: { "Content-Type": "application/json", Authorization: `Bearer ${rest.token}` },
  body: JSON.stringify({ status: "ACCEPTED" }),
});
assert(unpaid.status === 409 && unpaid.json.error?.code === "PAYMENT_REQUIRED", "unpaid accept blocked (PAYMENT_REQUIRED)", unpaid);

// 6. Forged webhook -> 401
const payRaw = JSON.stringify({
  id: "evt_" + Date.now(),
  type: "payment.succeeded",
  data: { order_id: o1.json.id, amount: o1.json.total },
});
const forged = await req("/api/payments/webhook", {
  method: "POST",
  headers: { "Content-Type": "application/json", "X-Signature": sign("wrong_secret", payRaw) },
  body: payRaw,
});
assert(forged.status === 401 && forged.json.error?.code === "INVALID_SIGNATURE", "forged webhook rejected (401)", forged);

// 7. Valid webhook + idempotent replay -> 200 processed, then already_processed
const paid = await req("/api/payments/webhook", {
  method: "POST",
  headers: { "Content-Type": "application/json", "X-Signature": sign(SECRET, payRaw) },
  body: payRaw,
});
assert(paid.status === 200 && paid.json.status === "processed", "signed webhook processed", paid);

const replayed = await req("/api/payments/webhook", {
  method: "POST",
  headers: { "Content-Type": "application/json", "X-Signature": sign(SECRET, payRaw) },
  body: payRaw,
});
assert(replayed.status === 200 && replayed.json.status === "already_processed", "webhook replay deduplicated", replayed);

// 8. ACCEPTED -> illegal DELIVERED skip rejected -> READY
const acc = await req(`/api/orders/${o1.json.id}/status`, {
  method: "POST",
  headers: { "Content-Type": "application/json", Authorization: `Bearer ${rest.token}` },
  body: JSON.stringify({ status: "ACCEPTED" }),
});
assert(acc.status === 200 && acc.json.status === "ACCEPTED", "paid order transitioned to ACCEPTED", acc);

const badSkip = await req(`/api/orders/${o1.json.id}/status`, {
  method: "POST",
  headers: { "Content-Type": "application/json", Authorization: `Bearer ${rest.token}` },
  body: JSON.stringify({ status: "DELIVERED" }),
});
assert(badSkip.status === 409 && badSkip.json.error?.code === "INVALID_TRANSITION", "illegal skip ACCEPTED->DELIVERED rejected (409)", badSkip);

const ready = await req(`/api/orders/${o1.json.id}/status`, {
  method: "POST",
  headers: { "Content-Type": "application/json", Authorization: `Bearer ${rest.token}` },
  body: JSON.stringify({ status: "READY" }),
});
assert(ready.status === 200 && ready.json.status === "READY", "order transitioned to READY (dispatch job enqueued)", ready);

// 9. Rider location ping
const ping = await req(`/api/riders/${rider.id}/location`, {
  method: "POST",
  headers: { "Content-Type": "application/json", Authorization: `Bearer ${rider.token}` },
  body: JSON.stringify({ lat: 28.6145, lng: 77.2095 }),
});
assert(ping.status === 200 && ping.json.status === "ok", "rider GPS ping ingested into Redis GEO", ping);

console.log("\nALL PHASE 2 CHECKS PASSED");
