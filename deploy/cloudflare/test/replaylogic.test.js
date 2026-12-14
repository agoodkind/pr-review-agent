import assert from "node:assert/strict";
import module from "node:module";
import test from "node:test";

import {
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
  nextWakeAt,
  replayDelayMs,
} from "../worker/replaylogic.js";

test("a thrown forward and a 500 both count as the container never seeing it", function () {
  assert.equal(forwardFailed(null), true);
  assert.equal(forwardFailed(new Response("", { status: 500 })), true);
});

test("an answer about the delivery counts as delivered", function () {
  for (const status of [202, 200, 400, 401, 404, 413, 502]) {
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
  assert.equal(deliverySettled(new Response("", { status: 502 })), true);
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
  assert.equal(await storage.get("delivery:expired-old"), undefined);
  assert.notEqual(await storage.get("delivery:active-1"), undefined);
  assert.equal(storage.alarmAt, (now - 5_000) + maxAgeMs);

  // Next alarm while circuit breaker is tripped must NOT forward to container.
  const active = await storage.get("delivery:active-1");
  active.firstSeen = Date.now() - maxAgeMs - 1000;
  await storage.put("delivery:active-1", active);

  await queue.alarm();

  assert.equal(fetchCalls, 1);
  assert.equal(await storage.get("delivery:active-1"), undefined);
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
