import assert from "node:assert/strict";
import test from "node:test";
import { purgeLegacyDriftStorage } from "../worker/replaylogic.js";
import { routeRequest } from "../worker/router.js";

function createMemoryStorage(data) {
  let lists = 0;
  return {
    get lists() {
      return lists;
    },
    async get(key) {
      return data.get(key);
    },
    async put(key, value) {
      data.set(key, value);
    },
    async delete(keys) {
      for (const key of Array.isArray(keys) ? keys : [keys]) {
        data.delete(key);
      }
    },
    async list({ prefix, limit }) {
      lists += 1;
      const matched = new Map();
      for (const key of [...data.keys()].sort()) {
        if (key.startsWith(prefix)) {
          matched.set(key, data.get(key));
          if (matched.size >= limit) {
            break;
          }
        }
      }
      return matched;
    },
  };
}

test("removed reassessment endpoint returns 404 without waking the container", async function () {
  let called = false;
  const response = await routeRequest(
    new Request("https://reviewer.example/internal/v1/reassessments", {
      method: "POST",
      body: JSON.stringify({ action: "query", key: "" }),
    }),
    {
      REVIEW_SERVICE_MODE: "legacy",
      PR_AGENT: {
        getByName() {
          called = true;
          throw new Error("container should not be invoked");
        },
      },
      REPLAY_QUEUE: {
        getByName() {
          called = true;
          throw new Error("replay queue should not be invoked");
        },
      },
    },
  );

  assert.equal(response.status, 404);
  assert.equal(called, false);
});

test("legacy cleanup removes drift and reassessment keys in bounded passes and preserves deliveries", async function () {
  const data = new Map();
  data.set("inventory-sweep", { version: 1 });
  data.set("drift-transition-counts", { counts: {} });
  data.set("reassessment:123:a/b#1", { key: "123:a/b#1", phase: "waiting" });
  data.set("delivery:d-1", { id: "d-1" });
  for (let index = 0; index < 1100; index += 1) {
    data.set(`target:${index}`, { index });
    data.set(`target-due:${String(index).padStart(16, "0")}:k`, { index });
  }
  const storage = createMemoryStorage(data);

  assert.equal(await purgeLegacyDriftStorage(storage), true);
  assert.equal(data.has("inventory-sweep"), false);
  assert.equal(data.has("drift-transition-counts"), false);
  assert.equal(data.get("legacy-drift-purged"), undefined);
  assert.equal(await purgeLegacyDriftStorage(storage), true);
  assert.equal(await purgeLegacyDriftStorage(storage), false);
  assert.equal(data.get("legacy-drift-purged"), true);
  assert.equal(data.get("legacy-reassessment-purged"), true);
  assert.deepEqual([...data.keys()].sort(), [
    "delivery:d-1",
    "legacy-drift-purged",
    "legacy-reassessment-purged",
  ]);
  const listsAfterDone = storage.lists;
  assert.equal(await purgeLegacyDriftStorage(storage), false);
  assert.equal(storage.lists, listsAfterDone);
});

test("legacy reassessment cleanup runs in bounded passes even after drift keys were already purged", async function () {
  const data = new Map();
  data.set("legacy-drift-purged", true);
  data.set("delivery:d-2", { id: "d-2" });
  for (let index = 0; index < 1100; index += 1) {
    data.set(`reassessment:${index}`, { index });
  }
  const storage = createMemoryStorage(data);

  assert.equal(await purgeLegacyDriftStorage(storage), true);
  assert.equal(data.get("legacy-reassessment-purged"), undefined);
  assert.equal(await purgeLegacyDriftStorage(storage), false);
  assert.equal(data.get("legacy-reassessment-purged"), true);
  assert.deepEqual([...data.keys()].sort(), [
    "delivery:d-2",
    "legacy-drift-purged",
    "legacy-reassessment-purged",
  ]);
  const listsAfterDone = storage.lists;
  assert.equal(await purgeLegacyDriftStorage(storage), false);
  assert.equal(storage.lists, listsAfterDone);
});
