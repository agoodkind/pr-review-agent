import assert from "node:assert/strict";
import module from "node:module";
import test from "node:test";

import {
  circuitCooldownMs,
  overdueAfterMs,
  deliverySettled,
  dueEntries,
  entryFromDelivery,
  firstDelayMs,
  forwardFailed,
  isExpired,
  isOverdue,
  maxAgeMs,
  maxAttempts,
  maxConsecutiveAlarmFailures,
  maxDelayMs,
  maxQueuedDeliveries,
  maxReplaysPerAlarm,
  minFailureWindowMs,
  nextWakeAt,
  replayDelayMs,
} from "../worker/replaylogic.js";

test("a thrown forward, 500, and 502 count as failed forwards requiring replay", function () {
  assert.equal(forwardFailed(null), true);
  assert.equal(forwardFailed(new Response("", { status: 500 })), true);
  assert.equal(forwardFailed(new Response("", { status: 502 })), true);
});

test("an answer about the delivery counts as delivered", function () {
  for (const status of [202, 200, 400, 401, 404, 413]) {
    assert.equal(forwardFailed(new Response("", { status })), false, `status ${status}`);
  }
});

// A full review queue is the one status the service returns that must be
// replayed rather than passed through. The delivery was admitted on GitHub and
// then dropped, so a check exists that nothing will finish, and GitHub does not
// redeliver on its own.
test("a full review queue is replayed rather than lost", function () {
  assert.equal(forwardFailed(new Response("", { status: 503 })), true);
});

test("the backoff doubles from its floor and stops at its cap", function () {
  assert.equal(replayDelayMs(0), firstDelayMs);
  assert.equal(replayDelayMs(1), firstDelayMs * 2);
  assert.equal(replayDelayMs(20), maxDelayMs);
});

test("an entry is flagged as overdue after one day", function () {
  const entry = entryFromDelivery("d1", "/p", {}, "{}", 1_000);
  assert.equal(isOverdue(entry, 1_000 + overdueAfterMs - 1), false);
  assert.equal(isOverdue(entry, 1_000 + overdueAfterMs), true);
});

test("admission remains pending until the service returns a terminal response", function () {
  assert.equal(deliverySettled(null), false);
  assert.equal(deliverySettled(new Response("", { status: 202 })), false);
  assert.equal(deliverySettled(new Response("", { status: 202, headers: { "X-Pr-Agent-Delivery-State": "pending" } })), false);
  assert.equal(deliverySettled(new Response("", { status: 202, headers: { "X-Pr-Agent-Delivery-State": "settled" } })), true);
  assert.equal(deliverySettled(new Response("", { status: 503 })), false);
  assert.equal(deliverySettled(new Response("", { status: 502 })), false);
  assert.equal(deliverySettled(new Response("", { status: 401 })), true);
});

test("replay bounds constants and expiration helper enforce attempt and age limits", function () {
  assert.equal(maxAttempts, 6);
  assert.equal(maxAgeMs, 30 * 60 * 1000);
  assert.equal(maxReplaysPerAlarm, 10);
  assert.equal(maxQueuedDeliveries, 50);
  assert.equal(maxConsecutiveAlarmFailures, 5);

  const entry = entryFromDelivery("d1", "/p", {}, "{}", 1_000);
  assert.equal(isExpired(entry, 1_000 + maxAgeMs - 1), false);
  assert.equal(isExpired(entry, 1_000 + maxAgeMs), true);

  const almostExhausted = { ...entry, attempts: maxAttempts - 1 };
  assert.equal(isExpired(almostExhausted, 1_000), false);

  const exhausted = { ...entry, attempts: maxAttempts };
  assert.equal(isExpired(exhausted, 1_000), true);
});

test("only entries whose backoff elapsed are due, and the alarm targets the earliest", function () {
  const early = entryFromDelivery("d1", "/p", {}, "{}", 0);
  const late = entryFromDelivery("d2", "/p", {}, "{}", 60_000);

  const due = dueEntries([early, late], firstDelayMs);
  assert.equal(due.length, 1);
  assert.equal(due[0].id, "d1");
  assert.equal(nextWakeAt([early, late]), early.notBefore);
  assert.equal(nextWakeAt([]), null);
});

test("a delivery with no identifier still gets a stable queue id", function () {
  const entry = entryFromDelivery("", "/p", {}, "{}", 0);
  assert.notEqual(entry.id, "");
});

module.registerHooks({
  resolve(specifier, context, nextResolve) {
    if (specifier === "cloudflare:workers") {
      return { url: "cloudflare:workers", shortCircuit: true };
    }
    return nextResolve(specifier, context);
  },
  load(url, context, nextLoad) {
    if (url === "cloudflare:workers") {
      return {
        format: "module",
        shortCircuit: true,
        source: "export class DurableObject { constructor(ctx, env) { this.ctx = ctx; this.env = env; } }",
      };
    }
    return nextLoad(url, context);
  },
});

const { WebhookReplayQueue } = await import("../worker/replay.js");

function createMemoryStorage() {
  const data = new Map();
  let alarmAt = null;
  const storage = {
    data,
    get alarmAt() {
      return alarmAt;
    },
    async get(key) {
      return data.get(key);
    },
    async put(key, value) {
      data.set(key, structuredClone(value));
    },
    async delete(keyOrKeys) {
      if (Array.isArray(keyOrKeys)) {
        for (const key of keyOrKeys) {
          data.delete(key);
        }
        return keyOrKeys.length;
      }
      return data.delete(keyOrKeys);
    },
    async list({ prefix = "", limit = Infinity } = {}) {
      const result = new Map();
      for (const [key, value] of data) {
        if (key.startsWith(prefix)) {
          result.set(key, structuredClone(value));
          if (result.size >= limit) {
            break;
          }
        }
      }
      return result;
    },
    async transaction(callback) {
      return callback(storage);
    },
    async setAlarm(timestamp) {
      alarmAt = timestamp;
    },
    async deleteAlarm() {
      alarmAt = null;
    },
  };
  return storage;
}

function createReplayQueue(storage, fetchHandler) {
  return new WebhookReplayQueue(
    { storage },
    {
      REVIEW_SERVICE_MODE: "legacy",
      PR_AGENT: {
        getByName() {
          return { fetch: fetchHandler };
        },
      },
    },
  );
}

test("202 pending responses reset consecutive_alarm_failures and cancel response body", async function () {
  const storage = createMemoryStorage();
  await storage.put("legacy-drift-purged", true);
  await storage.put("legacy-reassessment-purged", true);
  await storage.put("consecutive_alarm_failures", maxConsecutiveAlarmFailures - 1);

  const now = Date.now();
  await storage.put("delivery:d1", {
    id: "d1",
    path: "/api/v1/github_webhooks",
    headers: {},
    body: "{}",
    attempts: 0,
    notBefore: now - 1000,
    firstSeen: now,
  });

  let canceledCount = 0;
  const queue = createReplayQueue(storage, async function () {
    const stream = new ReadableStream({
      start(controller) {
        controller.enqueue(new TextEncoder().encode("pending"));
      },
      cancel() {
        canceledCount += 1;
      },
    });
    return new Response(stream, {
      status: 202,
      headers: { "X-Pr-Agent-Delivery-State": "pending" },
    });
  });

  await queue.alarm();

  assert.equal(await storage.get("consecutive_alarm_failures"), 0);
  assert.equal(canceledCount, 1);
  assert.notEqual(storage.alarmAt, null);
});

test("circuit breaker trips on forwardFailed, purges expired entries, and skips forwarding on cleanup alarm", async function () {
  const storage = createMemoryStorage();
  await storage.put("legacy-drift-purged", true);
  await storage.put("legacy-reassessment-purged", true);
  await storage.put("consecutive_alarm_failures", maxConsecutiveAlarmFailures - 1);

  const now = Date.now();
  await storage.put("delivery:expired-old", {
    id: "expired-old",
    path: "/api/v1/github_webhooks",
    headers: {},
    body: "{}",
    attempts: 1,
    notBefore: now + 60_000,
    firstSeen: now - maxAgeMs - 1000,
  });
  await storage.put("delivery:active-1", {
    id: "active-1",
    path: "/api/v1/github_webhooks",
    headers: {},
    body: "{}",
    attempts: 0,
    notBefore: now - 1000,
    firstSeen: now - 5_000,
  });

  let fetchCalls = 0;
  let canceledCount = 0;
  const queue = createReplayQueue(storage, async function () {
    fetchCalls += 1;
    const stream = new ReadableStream({
      start(controller) {
        controller.enqueue(new TextEncoder().encode("unavailable"));
      },
      cancel() {
        canceledCount += 1;
      },
    });
    return new Response(stream, { status: 503 });
  });

  await queue.alarm();

  assert.equal(fetchCalls, 1);
  assert.equal(canceledCount, 1);
  assert.equal(await storage.get("consecutive_alarm_failures"), maxConsecutiveAlarmFailures);
  const openUntil = await storage.get("circuit_open_until_ms");
  assert.equal(typeof openUntil, "number");
  assert.equal(await storage.get("delivery:expired-old"), undefined);
  assert.notEqual(await storage.get("delivery:active-1"), undefined);
  assert.equal(storage.alarmAt, openUntil);

  // Next alarm while circuit breaker cooldown is active must NOT forward to container.
  const active = await storage.get("delivery:active-1");
  active.firstSeen = Date.now() - maxAgeMs - 1000;
  await storage.put("delivery:active-1", active);

  await queue.alarm();

  assert.equal(fetchCalls, 1);
  assert.equal(await storage.get("delivery:active-1"), undefined);
  assert.equal(await storage.get("circuit_open_until_ms"), undefined);
  assert.equal(storage.alarmAt, null);
});

test("202 pending advances polls without burning maxAttempts and only expires at maxAgeMs", async function () {
  const storage = createMemoryStorage();
  await storage.put("legacy-drift-purged", true);
  await storage.put("legacy-reassessment-purged", true);

  const firstSeen = Date.now() - 60_000;
  await storage.put("delivery:pending-long", {
    id: "pending-long",
    path: "/api/v1/github_webhooks",
    headers: {},
    body: "{}",
    attempts: 1,
    polls: 0,
    notBefore: Date.now() - 1000,
    firstSeen,
  });

  const queue = createReplayQueue(storage, async function () {
    return new Response("pending", {
      status: 202,
      headers: { "X-Pr-Agent-Delivery-State": "pending" },
    });
  });

  for (let poll = 1; poll <= maxAttempts + 3; poll += 1) {
    const entry = await storage.get("delivery:pending-long");
    entry.notBefore = Date.now() - 1000;
    await storage.put("delivery:pending-long", entry);
    await queue.alarm();

    const updated = await storage.get("delivery:pending-long");
    assert.notEqual(updated, undefined, `poll ${poll} should not drop pending delivery`);
    assert.equal(updated.attempts, 1);
    assert.equal(updated.polls, poll);
  }

  const agedOut = await storage.get("delivery:pending-long");
  agedOut.firstSeen = Date.now() - maxAgeMs;
  agedOut.notBefore = Date.now() - 1000;
  await storage.put("delivery:pending-long", agedOut);
  await queue.alarm();
  assert.equal(await storage.get("delivery:pending-long"), undefined);
});

test("concurrent /enqueue during alarm preserves new delivery alarm and prevents failure increment", async function () {
  const storage = createMemoryStorage();
  await storage.put("legacy-drift-purged", true);
  await storage.put("legacy-reassessment-purged", true);

  const now = Date.now();
  await storage.put("delivery:in-flight", {
    id: "in-flight",
    path: "/api/v1/github_webhooks",
    headers: {},
    body: "{}",
    attempts: 0,
    polls: 0,
    notBefore: now - 1000,
    firstSeen: now - 5000,
  });

  let queue;
  queue = createReplayQueue(storage, async function () {
    const concurrentEntry = entryFromDelivery(
      "concurrent-new",
      "/api/v1/github_webhooks",
      {},
      "{}",
      Date.now(),
    );
    const enqueueResp = await queue.fetch(new Request("https://replay/enqueue", {
      method: "POST",
      body: JSON.stringify(concurrentEntry),
    }));
    assert.equal(enqueueResp.status, 200);
    return new Response("settled", {
      status: 202,
      headers: { "X-Pr-Agent-Delivery-State": "settled" },
    });
  });

  await queue.alarm();

  assert.equal(await storage.get("delivery:in-flight"), undefined);
  const concurrentStored = await storage.get("delivery:concurrent-new");
  assert.notEqual(concurrentStored, undefined);
  assert.notEqual(storage.alarmAt, null, "alarm must remain armed for concurrently enqueued delivery");

  // Concurrent enqueue during a failing alarm must also prevent consecutive_alarm_failures increment.
  await storage.put("delivery:failing-1", {
    id: "failing-1",
    path: "/api/v1/github_webhooks",
    headers: {},
    body: "{}",
    attempts: 0,
    polls: 0,
    notBefore: Date.now() - 1000,
    firstSeen: Date.now() - 5000,
  });

  let failingQueue;
  failingQueue = createReplayQueue(storage, async function () {
    const concurrentEntry = entryFromDelivery(
      "concurrent-2",
      "/api/v1/github_webhooks",
      {},
      "{}",
      Date.now(),
    );
    await failingQueue.fetch(new Request("https://replay/enqueue", {
      method: "POST",
      body: JSON.stringify(concurrentEntry),
    }));
    return new Response("unavailable", { status: 503 });
  });

  await failingQueue.alarm();
  assert.equal(await storage.get("consecutive_alarm_failures"), 0);
});

test("alarm rate-limits consecutive failure increments to minFailureWindowMs and probes again after circuitCooldownMs", async function () {
  const storage = createMemoryStorage();
  await storage.put("legacy-drift-purged", true);
  await storage.put("legacy-reassessment-purged", true);

  const now = Date.now();
  await storage.put("delivery:retry-1", {
    id: "retry-1",
    path: "/api/v1/github_webhooks",
    headers: {},
    body: "{}",
    attempts: 0,
    polls: 0,
    notBefore: now - 1000,
    firstSeen: now - 5000,
  });

  let healthy = false;
  let fetchCalls = 0;
  const queue = createReplayQueue(storage, async function () {
    fetchCalls += 1;
    if (healthy) {
      return new Response("settled", {
        status: 202,
        headers: { "X-Pr-Agent-Delivery-State": "settled" },
      });
    }
    return new Response("bad gateway", { status: 502 });
  });

  await queue.alarm();
  assert.equal(await storage.get("consecutive_alarm_failures"), 1);

  // Rapid second alarm within minFailureWindowMs must not increment consecutive_alarm_failures.
  const afterFirst = await storage.get("delivery:retry-1");
  afterFirst.notBefore = Date.now() - 1000;
  await storage.put("delivery:retry-1", afterFirst);
  await queue.alarm();
  assert.equal(await storage.get("consecutive_alarm_failures"), 1);
  assert.equal(fetchCalls, 2);

  // Trip circuit breaker after minFailureWindowMs elapses from 4 -> 5 failures.
  await storage.put("consecutive_alarm_failures", maxConsecutiveAlarmFailures - 1);
  await storage.put("last_alarm_failure_at_ms", Date.now() - minFailureWindowMs - 1000);
  const beforeTrip = await storage.get("delivery:retry-1");
  beforeTrip.notBefore = Date.now() - 1000;
  beforeTrip.attempts = 2;
  await storage.put("delivery:retry-1", beforeTrip);

  await queue.alarm();
  assert.equal(await storage.get("consecutive_alarm_failures"), maxConsecutiveAlarmFailures);
  const openUntil = await storage.get("circuit_open_until_ms");
  assert.ok(openUntil >= now + circuitCooldownMs - 1000);

  // Advance cooldown past circuit_open_until_ms: half-open probe forwards and settles!
  await storage.put("circuit_open_until_ms", Date.now() - 1);
  const dueForProbe = await storage.get("delivery:retry-1");
  dueForProbe.notBefore = Date.now() - 1000;
  await storage.put("delivery:retry-1", dueForProbe);
  healthy = true;

  await queue.alarm();
  assert.equal(await storage.get("delivery:retry-1"), undefined);
  assert.equal(await storage.get("consecutive_alarm_failures"), 0);
  assert.equal(await storage.get("circuit_open_until_ms"), undefined);
  assert.equal(storage.alarmAt, null);
});

test("POST /enqueue evicts expired entries before enforcing maxQueuedDeliveries", async function () {
  const storage = createMemoryStorage();
  const expiredAt = Date.now() - maxAgeMs - 1000;
  for (let i = 0; i < maxQueuedDeliveries; i += 1) {
    await storage.put(`delivery:expired-${i}`, {
      id: `expired-${i}`,
      path: "/api/v1/github_webhooks",
      headers: {},
      body: "{}",
      attempts: 1,
      notBefore: expiredAt,
      firstSeen: expiredAt,
    });
  }

  const queue = createReplayQueue(storage, async function () {
    return new Response("ok", { status: 202 });
  });

  const freshEntry = entryFromDelivery("fresh-1", "/api/v1/github_webhooks", {}, "{}", Date.now());
  const response = await queue.fetch(new Request("https://replay/enqueue", {
    method: "POST",
    body: JSON.stringify(freshEntry),
  }));

  assert.equal(response.status, 200);
  assert.deepEqual(await response.json(), { queued: "fresh-1" });
  const remaining = await storage.list({ prefix: "delivery:" });
  assert.equal(remaining.size, 1);
  assert.equal(remaining.has("delivery:fresh-1"), true);
});
