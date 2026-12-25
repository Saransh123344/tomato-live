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
  if (!cond) { console.error("FAIL:", msg, detail ?? ""); process.exit(1); }
  console.log("PASS:", msg);
}
function sign(raw) {
  const t = Math.floor(Date.now() / 1000);
  return `t=${t},v1=${crypto.createHmac("sha256", SECRET).update(`${t}.${raw}`).digest("hex")}`;
}

// 1. Provision 2 customers (to test cross-customer isolation), 1 restaurant, 1 rider
const actors = await req("/api/eval/actors", {
  method: "POST",
  headers: { "Content-Type": "application/json" },
  body: JSON.stringify({ riders: 1, restaurants: 1, customers: 2, near: { lat: 28.6139, lng: 77.2090 }, rider_capacity: 2 }),
});
const [custA, custB] = actors.json.customers;
const rest = actors.json.restaurants[0];
const rider = actors.json.riders[0];

// 2. Create & pay order for custA
const ord = (await req("/api/orders", {
  method: "POST",
  headers: { "Content-Type": "application/json", Authorization: `Bearer ${custA.token}`, "Idempotency-Key": "p4-" + Date.now() },
  body: JSON.stringify({ restaurant_id: rest.id, drop_lat: 28.6300, drop_lng: 77.2200 }),
})).json;

const payRaw = JSON.stringify({ id: "evt_p4_" + Date.now(), type: "payment.succeeded", data: { order_id: ord.id, amount: ord.total } });
await req("/api/payments/webhook", { method: "POST", headers: { "Content-Type": "application/json", "X-Signature": sign(payRaw) }, body: payRaw });

// 3. Open SSE stream for custA in the background
const sseEvents = [];
const ctrl = new AbortController();
const ssePromise = (async () => {
  const res = await fetch(`${BASE}/api/orders/${ord.id}/track?token=${custA.token}`, { signal: ctrl.signal });
  const reader = res.body.getReader();
  const dec = new TextDecoder();
  let buf = "";
  while (true) {
    const { value, done } = await reader.read();
    if (done) break;
    buf += dec.decode(value, { stream: true });
    for (const block of buf.split("\n\n")) {
      const dataLine = block.split("\n").find((l) => l.startsWith("data: "));
      if (dataLine) sseEvents.push(JSON.parse(dataLine.slice(6)));
    }
    buf = buf.slice(buf.lastIndexOf("\n\n") + 2);
  }
})().catch(() => {});

await new Promise((r) => setTimeout(r, 600));

// 4. Advance ACCEPTED -> READY, accept offer, PICKED_UP, move rider closer
const restHdr = { "Content-Type": "application/json", Authorization: `Bearer ${rest.token}` };
const riderHdr = { "Content-Type": "application/json", Authorization: `Bearer ${rider.token}` };
await req(`/api/orders/${ord.id}/status`, { method: "POST", headers: restHdr, body: JSON.stringify({ status: "ACCEPTED" }) });
await req(`/api/orders/${ord.id}/status`, { method: "POST", headers: restHdr, body: JSON.stringify({ status: "READY" }) });

let offer;
for (let i = 0; i < 20 && !offer; i++) {
  await new Promise((r) => setTimeout(r, 300));
  const o = await req(`/api/riders/${rider.id}/offers`, { headers: riderHdr });
  offer = (o.json.offers || []).find((x) => x.order_id === ord.id);
}
assert(!!offer, "dispatch offer received by rider");
await req(`/api/riders/${rider.id}/offers/${offer.offer_id}/accept`, { method: "POST", headers: riderHdr });
await req(`/api/orders/${ord.id}/status`, { method: "POST", headers: riderHdr, body: JSON.stringify({ status: "PICKED_UP" }) });

await req(`/api/riders/${rider.id}/location`, { method: "POST", headers: riderHdr, body: JSON.stringify({ lat: 28.6160, lng: 77.2110 }) });
await new Promise((r) => setTimeout(r, 300));
await req(`/api/riders/${rider.id}/location`, { method: "POST", headers: riderHdr, body: JSON.stringify({ lat: 28.6280, lng: 77.2190 }) });
await new Promise((r) => setTimeout(r, 500));
ctrl.abort();
await ssePromise;

const locEvents = sseEvents.filter((e) => e.type === "location_update");
assert(sseEvents.some((e) => e.type === "snapshot"), "SSE initial snapshot received", sseEvents);
assert(locEvents.length >= 2, "SSE live rider location events streamed", locEvents);
assert(locEvents[locEvents.length - 1].eta_seconds < locEvents[0].eta_seconds, "ETA decreased as rider moved closer", locEvents);

// 5. AI Support: custA gets grounded PICKED_UP answer; custB gets 403 FORBIDDEN
const aiA = await req("/api/support/ask", {
  method: "POST",
  headers: { "Content-Type": "application/json", Authorization: `Bearer ${custA.token}` },
  body: JSON.stringify({ order_id: ord.id, question: "Where is my order and why is it late?" }),
});
assert(aiA.status === 200 && aiA.json.status === "PICKED_UP" && aiA.json.answer.includes("PICKED_UP"), "AI support grounded in real PICKED_UP status", aiA);
console.log("AI response:", JSON.stringify(aiA.json, null, 2));


const aiB = await req("/api/support/ask", {
  method: "POST",
  headers: { "Content-Type": "application/json", Authorization: `Bearer ${custB.token}` },
  body: JSON.stringify({ order_id: ord.id, question: "Where is my order?" }),
});
assert(aiB.status === 403 && aiB.json.error?.code === "FORBIDDEN", "cross-customer AI support blocked (403)", aiB);

console.log("\nALL PHASE 4 CHECKS PASSED");
