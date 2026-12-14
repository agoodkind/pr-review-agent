import { DurableObject } from "cloudflare:workers";

import {
  circuitCooldownMs,
  deliverySettled,
  dueEntries,
  forwardFailed,
  isExpired,
  isOverdue,
  maxAgeMs,
  maxConsecutiveAlarmFailures,
  maxQueuedDeliveries,
  maxReplaysPerAlarm,
  minFailureWindowMs,
  nextWakeAt,
  purgeLegacyDriftStorage,
  replayDelayMs,
} from "./replaylogic.js";
import { fetchActiveReviewService, reviewServiceModeEnabled } from "./active-service.js";

const KEY_PREFIX = "delivery:";
const CONSECUTIVE_FAILURES_KEY = "consecutive_alarm_failures";
const LAST_FAILURE_AT_KEY = "last_alarm_failure_at_ms";
const CIRCUIT_OPEN_UNTIL_KEY = "circuit_open_until_ms";

function entryKey(id) {
  return KEY_PREFIX + id;
}

export class WebhookReplayQueue extends DurableObject {
  enqueueGeneration = 0;

  async fetch(request) {
    const path = new URL(request.url).pathname;
    if (request.method !== "POST") {
      return new Response("not found", { status: 404 });
    }

    if (path === "/enqueue") {
      const entry = await request.json();
      if (typeof entry.id !== "string" || entry.id === "") {
        return new Response("invalid delivery", { status: 400 });
      }
      const now = Date.now();
      const queued = await this.ctx.storage.transaction(async (transaction) => {
        const key = entryKey(entry.id);
        if ((await transaction.get(key)) === undefined) {
          const currentEntries = await transaction.list({ prefix: KEY_PREFIX });
          let activeCount = 0;
          const expiredKeys = [];
          for (const [existingKey, existingEntry] of currentEntries) {
            if (isExpired(existingEntry, now)) {
              expiredKeys.push(existingKey);
            } else {
              activeCount += 1;
            }
          }
          if (expiredKeys.length > 0) {
            await transaction.delete(expiredKeys);
          }
          if (activeCount >= maxQueuedDeliveries) {
            return false;
          }
          await transaction.put(key, entry);
        }
        await transaction.put(CONSECUTIVE_FAILURES_KEY, 0);
        await transaction.delete(CIRCUIT_OPEN_UNTIL_KEY);
        return true;
      });
      if (!queued) {
        return new Response("replay queue full", { status: 503 });
      }
      this.enqueueGeneration += 1;
      await this.armAlarm();
      return Response.json({ queued: entry.id });
    }

    if (path === "/settle") {
      const { id } = await request.json();
      if (typeof id !== "string" || id === "") {
        return new Response("invalid delivery", { status: 400 });
      }
      await this.ctx.storage.delete(entryKey(id));
      await this.armAlarm();
      return Response.json({ settled: id });
    }

    return new Response("not found", { status: 404 });
  }

  async alarm() {
    if (!reviewServiceModeEnabled(this.env)) {
      await this.ctx.storage.deleteAlarm();
      console.log(JSON.stringify({ message: "webhook replay skipped: review service disabled" }));
      return;
    }

    const now = Date.now();
    const generationAtStart = this.enqueueGeneration;
    const moreLegacyDrift = await purgeLegacyDriftStorage(this.ctx.storage);
    const circuitOpenUntil = await this.ctx.storage.get(CIRCUIT_OPEN_UNTIL_KEY);
    if (typeof circuitOpenUntil === "number") {
      if (now < circuitOpenUntil) {
        await this.purgeExpiredAndArmCleanup(now, moreLegacyDrift, circuitOpenUntil);
        return;
      }
      await this.ctx.storage.delete(CIRCUIT_OPEN_UNTIL_KEY);
    }

    const entryMap = await this.ctx.storage.list({ prefix: KEY_PREFIX });
    const due = dueEntries([...entryMap.values()], now).slice(0, maxReplaysPerAlarm);

    let failedCount = 0;
    let healthyCount = 0;
    for (const entry of due) {
      if (isExpired(entry, now)) {
        await this.ctx.storage.delete(entryKey(entry.id));
        console.log(JSON.stringify({
          message: "webhook replay dropped",
          deliveryId: entry.id,
          attempts: entry.attempts,
          firstSeen: entry.firstSeen,
        }));
        continue;
      }

      const outcome = await this.replayOne(entry, now);
      if (outcome.failed) {
        failedCount += 1;
      } else {
        healthyCount += 1;
      }
    }

    if (healthyCount > 0) {
      await this.ctx.storage.put(CONSECUTIVE_FAILURES_KEY, 0);
      await this.ctx.storage.delete([CIRCUIT_OPEN_UNTIL_KEY, LAST_FAILURE_AT_KEY]);
    } else if (failedCount > 0 && this.enqueueGeneration === generationAtStart) {
      const lastFailureAt = await this.ctx.storage.get(LAST_FAILURE_AT_KEY);
      if (lastFailureAt === undefined || now - lastFailureAt >= minFailureWindowMs) {
        const previousFailures = (await this.ctx.storage.get(CONSECUTIVE_FAILURES_KEY)) ?? 0;
        const consecutiveFailures = previousFailures + 1;
        await this.ctx.storage.put(CONSECUTIVE_FAILURES_KEY, consecutiveFailures);
        await this.ctx.storage.put(LAST_FAILURE_AT_KEY, now);
        if (consecutiveFailures >= maxConsecutiveAlarmFailures) {
          const openUntil = now + circuitCooldownMs;
          await this.ctx.storage.put(CIRCUIT_OPEN_UNTIL_KEY, openUntil);
          console.error(JSON.stringify({
            message: "webhook replay circuit breaker tripped",
            consecutiveFailures,
            circuitOpenUntil: openUntil,
          }));
          await this.purgeExpiredAndArmCleanup(now, moreLegacyDrift, openUntil);
          return;
        }
      }
    }

    await this.armAlarm(moreLegacyDrift);
  }

  async purgeExpiredAndArmCleanup(now, moreLegacyDrift = false, circuitOpenUntil = null) {
    const entryMap = await this.ctx.storage.list({ prefix: KEY_PREFIX });
    for (const [key, entry] of entryMap) {
      if (isExpired(entry, now)) {
        await this.ctx.storage.delete(key);
        entryMap.delete(key);
        console.log(JSON.stringify({
          message: "webhook replay dropped",
          deliveryId: entry.id,
          attempts: entry.attempts,
          firstSeen: entry.firstSeen,
        }));
      }
    }

    let wakeAt = null;
    for (const entry of entryMap.values()) {
      const expiresAt = entry.firstSeen + maxAgeMs;
      if (wakeAt === null || expiresAt < wakeAt) {
        wakeAt = expiresAt;
      }
    }
    if (wakeAt !== null && circuitOpenUntil !== null) {
      wakeAt = Math.min(circuitOpenUntil, wakeAt);
    } else if (wakeAt === null) {
      await this.ctx.storage.delete(CIRCUIT_OPEN_UNTIL_KEY);
    }
    if (moreLegacyDrift) {
      const nextPurgeAt = Date.now() + 1000;
      wakeAt = wakeAt === null ? nextPurgeAt : Math.min(wakeAt, nextPurgeAt);
    }
    if (wakeAt === null) {
      await this.ctx.storage.deleteAlarm();
      return;
    }
    await this.ctx.storage.setAlarm(Math.max(wakeAt, Date.now() + 1000));
  }

  async replayOne(entry, now) {
    if (isOverdue(entry, now) && !entry.overdueLogged) {
      console.error(JSON.stringify({ message: "webhook review overdue", deliveryId: entry.id, firstSeen: entry.firstSeen }));
      entry.overdueLogged = true;
    }

    let response = null;
    try {
      response = await fetchActiveReviewService(new Request(`https://replay${entry.path}`, {
        method: "POST",
        headers: entry.headers,
        body: entry.body,
      }), this.env);
    } catch (error) {
      console.error(JSON.stringify({ message: "webhook replay failed", deliveryId: entry.id, error: String(error) }));
    }

    const settled = deliverySettled(response);
    const failed = forwardFailed(response);
    await response?.body?.cancel();

    if (settled) {
      await this.ctx.storage.delete(entryKey(entry.id));
      console.log(JSON.stringify({ message: "webhook review settled", deliveryId: entry.id, status: response.status }));
      return { status: "settled", failed: false };
    }

    const result = await this.ctx.storage.transaction(async (transaction) => {
      const key = entryKey(entry.id);
      const current = await transaction.get(key);
      if (current === undefined) {
        return { status: "missing" };
      }
      let backoffStep;
      if (failed) {
        current.attempts += 1;
        backoffStep = current.attempts;
      } else {
        current.polls = (current.polls ?? 0) + 1;
        backoffStep = current.polls;
      }
      if (isExpired(current, now)) {
        await transaction.delete(key);
        return { status: "dropped", entry: current };
      }
      current.notBefore = now + replayDelayMs(backoffStep);
      current.overdueLogged = entry.overdueLogged;
      await transaction.put(key, current);
      return { status: "requeued", entry: current };
    });

    if (result.status === "dropped") {
      console.log(JSON.stringify({
        message: "webhook replay dropped",
        deliveryId: entry.id,
        attempts: result.entry.attempts,
        firstSeen: result.entry.firstSeen,
      }));
    }
    return { ...result, failed };
  }

  async armAlarm(moreLegacyDrift = false) {
    const activeEntries = [...(await this.ctx.storage.list({ prefix: KEY_PREFIX })).values()];
    let wakeAt = nextWakeAt(activeEntries);
    if (moreLegacyDrift) {
      const nextPurgeAt = Date.now() + 1000;
      wakeAt = wakeAt === null ? nextPurgeAt : Math.min(wakeAt, nextPurgeAt);
    }
    if (wakeAt === null) {
      await this.ctx.storage.deleteAlarm();
      return;
    }
    await this.ctx.storage.setAlarm(Math.max(wakeAt, Date.now() + 1000));
  }
}
