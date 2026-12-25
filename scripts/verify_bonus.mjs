import crypto from "node:crypto";

const BASE = "https://52.184.82.94.sslip.io";
const SECRET = "whsec_aiopen_r2_test";

async function req(path, opts = {}) {
  const res = await fetch(BASE + path, opts);
  const text = await res.text();
  let json;
  try { json = JSON.parse(text); } catch { json = text; }
  return { status: res.status, headers: res.headers, json };
}
function assert(cond, msg, detail) {
  if (!cond) { console.error("FAIL:", msg, detail ?? ""); process.exit(1); }
  console.log("PASS:", msg);
}
function sign(raw) {
  const t = Math.floor(Date.now() / 1000);
  return `t=${t},v1=${crypto.createHmac("sha256", SECRET).update(`${t}.${raw}`).digest("hex")}`;
}

// 1. Order Batching (2 route-compatible orders -> 1 rider with capacity 2)
const isolated = { lat: 28.765, lng: 77.045 };
const actors = await req("/api/eval/actors", {
  method: "POST",
  headers: { "Content-Type": "application/json" },
  body: JSON.stringify({ riders: 1, restaurants: 1, customers: 2, rider_capacity: 2, near: isolated }),
});
assert(actors.status === 200, "eval actors created for batching test", actors.json);

const [custA, custB] = actors.json.customers;
const rest = actors.json.restaurants[0];
const rider = actors.json.riders[0];
const restHdr = { "Content-Type": "application/json", Authorization: `Bearer ${rest.token}` };
const riderHdr = { "Content-Type": "application/json", Authorization: `Bearer ${rider.token}` };

// Ensure rider is fresh in Redis GEO right next to the restaurant
await req(`/api/riders/${rider.id}/location`, {
  method: "POST",
  headers: riderHdr,
  body: JSON.stringify(isolated),
});

async function createAndReady(cust, dropLat, dropLng, tag) {
  const ord = (await req("/api/orders", {
    method: "POST",
    headers: { "Content-Type": "application/json", Authorization: `Bearer ${cust.token}`, "Idempotency-Key": `b-${tag}-${Date.now()}` },
    body: JSON.stringify({ restaurant_id: rest.id, drop_lat: dropLat, drop_lng: dropLng }),
  })).json;

  const payRaw = JSON.stringify({ id: `evt_b_${tag}_${Date.now()}`, type: "payment.succeeded", data: { order_id: ord.id, amount: ord.total } });
  await req("/api/payments/webhook", { method: "POST", headers: { "Content-Type": "application/json", "X-Signature": sign(payRaw) }, body: payRaw });
  await req(`/api/orders/${ord.id}/status`, { method: "POST", headers: restHdr, body: JSON.stringify({ status: "ACCEPTED" }) });
  await req(`/api/orders/${ord.id}/status`, { method: "POST", headers: restHdr, body: JSON.stringify({ status: "READY" }) });
  return ord;
}

const ord1 = await createAndReady(custA, 28.771, 77.051, "1");
const ord2 = await createAndReady(custB, 28.772, 77.052, "2");

const acceptedOrders = new Set();
for (let i = 0; i < 25 && acceptedOrders.size < 2; i++) {
  await new Promise((r) => setTimeout(r, 300));
  const o = await req(`/api/riders/${rider.id}/offers`, { headers: riderHdr });
  for (const off of o.json.offers || []) {
    if (off.order_id === ord1.id || off.order_id === ord2.id) {
      const acc = await req(`/api/riders/${rider.id}/offers/${off.offer_id}/accept`, { method: "POST", headers: riderHdr });
      if (acc.status === 200) acceptedOrders.add(off.order_id);
    }
  }
}
assert(acceptedOrders.size === 2, "single rider batched 2 route-compatible orders", [...acceptedOrders]);

// 2. Surge-Aware Assignment telemetry (/api/ops/surge)
const adminLogin = await req("/api/auth/login", {
  method: "POST",
  headers: { "Content-Type": "application/json" },
  body: JSON.stringify({ email: "admin@tomato.live", password: "demo1234" }),
});
const surge = await req("/api/ops/surge", {
  headers: { Authorization: `Bearer ${adminLogin.json.token}` },
});
assert(
  surge.status === 200 && typeof surge.json.surge_multiplier === "number" && surge.json.batched_riders >= 1,
  "ops surge telemetry live with active batched rider",
  surge.json
);
console.log("Surge snapshot:", JSON.stringify(surge.json));

// 3. Per-user Rate Limiting (180 req/min on throwaway eval user -> 429 + headers)
let got429 = null;
for (let batch = 0; batch < 7 && !got429; batch++) {
  const results = await Promise.all(
    Array.from({ length: 30 }, () =>
      req("/api/auth/me", { headers: { Authorization: `Bearer ${custA.token}` } })
    )
  );
  got429 = results.find((r) => r.status === 429) ?? null;
}
assert(
  !!got429 && got429.json?.error?.code === "RATE_LIMITED" && !!got429.headers.get("retry-after"),
  "per-user rate limiter returned 429 RATE_LIMITED with Retry-After header",
  got429 ? { status: got429.status, retryAfter: got429.headers.get("retry-after"), body: got429.json } : null
);

console.log("\nALL BONUS (+30) CHECKS PASSED");
