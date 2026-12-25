import crypto from "node:crypto";

const BASE = process.env.BASE_URL || "https://52.184.82.94.sslip.io";
const SECRET = process.env.WEBHOOK_SECRET || "whsec_aiopen_r2_test";
const NUM_RIDERS = Number(process.env.NUM_RIDERS || 100);
const NUM_RESTAURANTS = Number(process.env.NUM_RESTAURANTS || 10);
const NUM_CUSTOMERS = Number(process.env.NUM_CUSTOMERS || 50);
const NUM_ORDERS = Number(process.env.NUM_ORDERS || 300);

async function req(path, opts = {}, retries = 2) {
  for (let attempt = 0; ; attempt++) {
    try {
      const res = await fetch(BASE + path, opts);
      const text = await res.text();
      let json;
      try { json = JSON.parse(text); } catch { json = text; }
      return { status: res.status, json };
    } catch (err) {
      if (attempt >= retries) throw err;
      await sleep(250 * (attempt + 1));
    }
  }
}

function sign(rawBody) {
  const t = Math.floor(Date.now() / 1000);
  const v1 = crypto.createHmac("sha256", SECRET).update(`${t}.${rawBody}`).digest("hex");
  return `t=${t},v1=${v1}`;
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

const startedAt = Date.now();
console.log(`Starting simulator against ${BASE}: ${NUM_RIDERS} riders, ${NUM_ORDERS} orders...`);

// 1. Provision actors
const actorsRes = await req("/api/eval/actors", {
  method: "POST",
  headers: { "Content-Type": "application/json" },
  body: JSON.stringify({
    riders: NUM_RIDERS,
    restaurants: NUM_RESTAURANTS,
    customers: NUM_CUSTOMERS,
    near: { lat: 28.6139, lng: 77.2090 },
    rider_capacity: 2,
  }),
});
if (actorsRes.status !== 200) {
  console.error("Failed to create eval actors:", actorsRes);
  process.exit(1);
}
const { riders, restaurants, customers } = actorsRes.json;
console.log(`Provisioned ${riders.length} riders, ${restaurants.length} restaurants, ${customers.length} customers.`);

// Track invariants client-side too
const orderAssignedTo = new Map();
let doubleAssignments = 0;
let deliveredCount = 0;
let stopRiders = false;

// 2. Start rider loops (GPS pings + poll offers + accept + pickup + deliver)
const riderLoops = riders.map((rider, idx) =>
  (async () => {
    let lat = 28.6139 + ((idx % 10) - 5) * 0.002;
    let lng = 77.2090 + (Math.floor(idx / 10) - 5) * 0.002;
    let lastPing = 0;
    const headers = { "Content-Type": "application/json", Authorization: `Bearer ${rider.token}` };

    while (!stopRiders) {
      const now = Date.now();
      if (now - lastPing >= 5000) {
        lat += (Math.random() - 0.5) * 0.0005;
        lng += (Math.random() - 0.5) * 0.0005;
        await req(`/api/riders/${rider.id}/location`, {
          method: "POST",
          headers,
          body: JSON.stringify({ lat, lng }),
        });
        lastPing = now;
      }

      const offRes = await req(`/api/riders/${rider.id}/offers`, { headers });
      const offers = offRes.json?.offers || [];
      for (const off of offers) {
        const acc = await req(`/api/riders/${rider.id}/offers/${off.offer_id}/accept`, {
          method: "POST",
          headers,
        });
        if (acc.status === 200) {
          if (orderAssignedTo.has(off.order_id) && orderAssignedTo.get(off.order_id) !== rider.id) {
            doubleAssignments++;
            console.error(`DOUBLE ASSIGNMENT on ${off.order_id}: ${orderAssignedTo.get(off.order_id)} vs ${rider.id}`);
          }
          orderAssignedTo.set(off.order_id, rider.id);

          // Simulate pickup and delivery
          await req(`/api/orders/${off.order_id}/status`, {
            method: "POST",
            headers,
            body: JSON.stringify({ status: "PICKED_UP" }),
          });
          await sleep(200);
          const del = await req(`/api/orders/${off.order_id}/status`, {
            method: "POST",
            headers,
            body: JSON.stringify({ status: "DELIVERED" }),
          });
          if (del.status === 200) deliveredCount++;
        }
      }
      await sleep(300 + Math.floor(Math.random() * 200));
    }
  })()
);

// 3. Fire 300 orders in batches of 15 concurrent workers
let orderIdx = 0;
let readyCount = 0;

async function orderWorker() {
  while (true) {
    const i = orderIdx++;
    if (i >= NUM_ORDERS) return;
    const cust = customers[i % customers.length];
    const rest = restaurants[i % restaurants.length];

    const oRes = await req("/api/orders", {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        Authorization: `Bearer ${cust.token}`,
        "Idempotency-Key": `sim-${startedAt}-${i}`,
      },
      body: JSON.stringify({ restaurant_id: rest.id }),
    });
    if (oRes.status !== 201 && oRes.status !== 200) {
      console.error(`Order ${i} create failed:`, oRes.status);
      continue;
    }
    const order = oRes.json;

    const payRaw = JSON.stringify({
      id: `sim_evt_${startedAt}_${i}`,
      type: "payment.succeeded",
      data: { order_id: order.id, amount: order.total },
    });
    await req("/api/payments/webhook", {
      method: "POST",
      headers: { "Content-Type": "application/json", "X-Signature": sign(payRaw) },
      body: payRaw,
    });

    const restHeaders = { "Content-Type": "application/json", Authorization: `Bearer ${rest.token}` };
    await req(`/api/orders/${order.id}/status`, {
      method: "POST",
      headers: restHeaders,
      body: JSON.stringify({ status: "ACCEPTED" }),
    });
    const rRes = await req(`/api/orders/${order.id}/status`, {
      method: "POST",
      headers: restHeaders,
      body: JSON.stringify({ status: "READY" }),
    });
    if (rRes.status === 200) readyCount++;
  }
}

await Promise.all(Array.from({ length: 15 }, () => orderWorker()));
console.log(`All ${readyCount}/${NUM_ORDERS} orders marked READY in ${((Date.now() - startedAt) / 1000).toFixed(1)}s. Waiting for deliveries...`);

// Wait up to 90s for all READY orders to be delivered
const deadline = Date.now() + 90_000;
while (deliveredCount < readyCount && Date.now() < deadline) {
  await sleep(1000);
  process.stdout.write(`\rDelivered: ${deliveredCount}/${readyCount} (assigned: ${orderAssignedTo.size})   `);
}
stopRiders = true;
await Promise.allSettled(riderLoops);

const elapsed = ((Date.now() - startedAt) / 1000).toFixed(1);
console.log(`\n\n=== SIMULATOR SUMMARY (${elapsed}s) ===`);
console.log(`Ready orders:       ${readyCount}/${NUM_ORDERS}`);
console.log(`Delivered orders:   ${deliveredCount}/${readyCount}`);
console.log(`Double assignments: ${doubleAssignments}`);

if (doubleAssignments > 0 || deliveredCount < readyCount) {
  process.exit(1);
}
