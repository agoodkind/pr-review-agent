import assert from "node:assert/strict";
import { registerHooks } from "node:module";
import test from "node:test";
import runtimeConfig from "../../../runtime.json" with { type: "json" };

const stubContainersUrl = "stub:cloudflare-containers";
const stubWorkersUrl = "stub:cloudflare-workers";

const hook = registerHooks({
  resolve(specifier, context, nextResolve) {
    if (specifier === "cloudflare:workers") {
      return { shortCircuit: true, url: stubWorkersUrl };
    }
    if (specifier === "@cloudflare/containers") {
      return { shortCircuit: true, url: stubContainersUrl };
    }
    return nextResolve(specifier, context);
  },
  load(url, context, nextLoad) {
    if (url === stubWorkersUrl) {
      return {
        format: "module",
        shortCircuit: true,
        source: `
          export class WorkerEntrypoint {
            constructor(ctx, env) {
              this.ctx = ctx;
              this.env = env;
            }
          }
        `,
      };
    }
    if (url === stubContainersUrl) {
      return {
        format: "module",
        shortCircuit: true,
        source: `
          export class Container {
            constructor(ctx, env) {
              this.ctx = ctx;
              this.env = env;
            }
            async fetch(request) {
              if (typeof this.onSuperFetch === "function") {
                return this.onSuperFetch(request);
              }
              return new Response("ok", { status: 200 });
            }
            async onActivityExpired() {
              if (typeof this.onSuperActivityExpired === "function") {
                return this.onSuperActivityExpired();
              }
            }
            async destroy() {
              if (typeof this.onDestroy === "function") {
                return this.onDestroy();
              }
            }
            renewActivityTimeout() {
              if (typeof this.onRenewActivityTimeout === "function") {
                return this.onRenewActivityTimeout();
              }
            }
          }
        `,
      };
    }
    return nextLoad(url, context);
  },
});

const { ReviewContainer } = await import("../worker/container.js");
const { default: reviewServiceWorker, ReviewService, ReviewServiceContainer } = await import("../service/index.js");
hook.deregister();

function createStorage(values = {}) {
  const entries = new Map(Object.entries(values));
  return {
    async get(key) {
      return entries.get(key);
    },
    async put(key, value) {
      entries.set(key, value);
    },
    async delete(key) {
      entries.delete(key);
    },
  };
}

test("service worker forwards requests through container fetch without DO RPC configureRuntime", async function () {
  const calls = [];
  const forwardedRequests = [];
  const expectedResponse = new Response("accepted", { status: 202 });
  const env = {
    RUNTIME_CONFIGURATION: {
      async getConfiguration() {
        calls.push("getConfiguration");
        return {};
      },
    },
    REVIEW_CONTAINER: {
      getByName(name) {
        calls.push(`getByName:${name}`);
        return {
          async configureRuntime() {
            calls.push("configureRuntime");
          },
          async fetch(request) {
            calls.push("container.fetch");
            forwardedRequests.push(request);
            return expectedResponse;
          },
        };
      },
    },
  };

  const service = new ReviewService({}, env);
  const webhookRequest = new Request("https://service.invalid/api/v1/github_webhooks", {
    method: "POST",
    body: "{}",
  });
  const serviceResponse = await service.fetch(webhookRequest);

  assert.equal(serviceResponse, expectedResponse);
  assert.deepEqual(calls, ["getByName:review-service", "container.fetch"]);
  assert.deepEqual(forwardedRequests, [webhookRequest]);

  const rootRequest = new Request("https://service.invalid/", { method: "GET" });
  const rootResponse = await reviewServiceWorker.fetch(rootRequest, env);
  assert.equal(rootResponse, expectedResponse);
  assert.deepEqual(calls, [
    "getByName:review-service",
    "container.fetch",
    "getByName:review-service",
    "container.fetch",
  ]);
  assert.deepEqual(forwardedRequests, [webhookRequest, rootRequest]);

  const healthRequest = new Request("https://service.invalid/health", { method: "GET" });
  const healthResponse = await reviewServiceWorker.fetch(healthRequest, env);
  assert.equal(healthResponse.status, 200);
  assert.deepEqual(await healthResponse.json(), { status: "ok" });
  assert.equal(forwardedRequests.length, 2);

  for (const path of ["/favicon.ico", "/robots.txt"]) {
    const unknownResponse = await reviewServiceWorker.fetch(
      new Request(`https://service.invalid${path}`, { method: "GET" }),
      env,
    );
    assert.equal(unknownResponse.status, 404, path);
  }
  const wrongRootMethod = await reviewServiceWorker.fetch(
    new Request("https://service.invalid/", { method: "POST" }),
    env,
  );
  assert.equal(wrongRootMethod.status, 405);
  const wrongHealthMethod = await reviewServiceWorker.fetch(
    new Request("https://service.invalid/health", { method: "POST" }),
    env,
  );
  assert.equal(wrongHealthMethod.status, 405);
  assert.equal(forwardedRequests.length, 2);
});

test("service worker rejects forwarding when required bindings are missing", async function () {
  const request = new Request("https://service.invalid/", { method: "GET" });

  const missingConfigEnv = {
    REVIEW_CONTAINER: {
      getByName() {
        assert.fail("REVIEW_CONTAINER.getByName must not run when RUNTIME_CONFIGURATION is missing");
      },
    },
  };
  await assert.rejects(
    new ReviewService({}, missingConfigEnv).fetch(request),
    /review service requires RUNTIME_CONFIGURATION and REVIEW_CONTAINER bindings/,
  );
  await assert.rejects(
    reviewServiceWorker.fetch(request, missingConfigEnv),
    /review service requires RUNTIME_CONFIGURATION and REVIEW_CONTAINER bindings/,
  );

  const missingContainerEnv = {
    RUNTIME_CONFIGURATION: {
      async getConfiguration() {
        assert.fail("getConfiguration must not run when REVIEW_CONTAINER is missing");
      },
    },
  };
  await assert.rejects(
    new ReviewService({}, missingContainerEnv).fetch(request),
    /review service requires RUNTIME_CONFIGURATION and REVIEW_CONTAINER bindings/,
  );
  await assert.rejects(
    reviewServiceWorker.fetch(request, missingContainerEnv),
    /review service requires RUNTIME_CONFIGURATION and REVIEW_CONTAINER bindings/,
  );
});

test("ReviewContainer fetch configures runtime before calling super fetch", async function () {
  const configuration = {
    environment: {
      PORT: "8080",
      GITHUB_WEBHOOK_SECRET: "secret", // gitleaks:allow
    },
    port: 8080,
    sleepAfter: "5m",
  };
  const events = [];
  let observedDuringSuperFetch = null;

  const container = new ReviewContainer(
    { storage: createStorage() },
    {
      RUNTIME_CONFIGURATION: {
        async getConfiguration() {
          events.push("getConfiguration");
          return configuration;
        },
      },
    },
  );
  container.onSuperFetch = async function (request) {
    events.push("super.fetch");
    observedDuringSuperFetch = {
      url: request.url,
      envVars: this.envVars,
      defaultPort: this.defaultPort,
      sleepAfter: this.sleepAfter,
      forwardingRequests: this.forwardingRequests,
    };
    return new Response("proxied", { status: 202 });
  };

  const response = await container.fetch(new Request("https://container.invalid/"));

  assert.equal(response.status, 202);
  assert.deepEqual(events, ["getConfiguration", "super.fetch"]);
  assert.deepEqual(observedDuringSuperFetch, {
    url: "https://container.invalid/",
    envVars: configuration.environment,
    defaultPort: 8080,
    sleepAfter: "5m",
    forwardingRequests: 1,
  });
  assert.equal(container.forwardingRequests, 0);
});

test("ReviewContainer fetch returns 503 and skips runtime configuration when paused", async function () {
  let getConfigurationCalled = false;
  let superFetchCalled = false;

  const container = new ReviewContainer(
    { storage: createStorage({ review_handoff_paused: true }) },
    {
      RUNTIME_CONFIGURATION: {
        async getConfiguration() {
          getConfigurationCalled = true;
          return {};
        },
      },
    },
  );
  container.onSuperFetch = async function () {
    superFetchCalled = true;
    return new Response("ok", { status: 200 });
  };

  const response = await container.fetch(new Request("https://container.invalid/"));

  assert.equal(response.status, 503);
  assert.equal(await response.text(), "review work is paused for deployment");
  assert.equal(getConfigurationCalled, false);
  assert.equal(superFetchCalled, false);
  assert.equal(container.forwardingRequests, 0);
});

test("ReviewContainer fetch preserves existing configuration when RUNTIME_CONFIGURATION is absent", async function () {
  let observed = null;

  const container = new ReviewContainer({ storage: createStorage() }, {});
  container.envVars = { LEGACY: "true" };
  container.defaultPort = 9090;
  container.sleepAfter = "10m";
  container.onSuperFetch = async function () {
    observed = {
      envVars: this.envVars,
      defaultPort: this.defaultPort,
      sleepAfter: this.sleepAfter,
      forwardingRequests: this.forwardingRequests,
    };
    return new Response("legacy-ok", { status: 200 });
  };

  const response = await container.fetch(new Request("https://container.invalid/"));

  assert.equal(response.status, 200);
  assert.deepEqual(observed, {
    envVars: { LEGACY: "true" },
    defaultPort: 9090,
    sleepAfter: "10m",
    forwardingRequests: 1,
  });
  assert.equal(container.forwardingRequests, 0);
});

test("ReviewContainer fetch rejects invalid runtime configuration before calling super fetch", async function () {
  let superFetchCalled = false;

  const container = new ReviewContainer(
    { storage: createStorage() },
    {
      RUNTIME_CONFIGURATION: {
        async getConfiguration() {
          return { environment: {}, port: 0, sleepAfter: "5m" };
        },
      },
    },
  );
  container.onSuperFetch = async function () {
    superFetchCalled = true;
    return new Response("ok", { status: 200 });
  };

  await assert.rejects(
    container.fetch(new Request("https://container.invalid/")),
    /review service requires a valid runtime configuration/,
  );
  assert.equal(superFetchCalled, false);
  assert.equal(container.forwardingRequests, 0);
});

test("ReviewContainer onActivityExpired destroys unresponsive container after consecutive idle check failures", async function () {
  const events = [];
  const ctx = {
    storage: createStorage(),
    container: { running: true },
    async blockConcurrencyWhile(fn) {
      return fn();
    },
  };
  const container = new ReviewContainer(ctx, {});
  await container.onStart();
  assert.equal(typeof await ctx.storage.get("container_last_activity_at_ms"), "number");
  container.readDrainState = async function (action) {
    events.push(`readDrainState:${action}`);
    throw new Error("review service drain state is unavailable");
  };
  container.onRenewActivityTimeout = function () {
    events.push("renewActivityTimeout");
  };
  container.onDestroy = async function () {
    events.push("destroy");
    ctx.container.running = false;
  };
  container.onSuperActivityExpired = async function () {
    events.push("super.onActivityExpired");
  };

  await container.onActivityExpired();
  assert.deepEqual(events, ["readDrainState:idle", "renewActivityTimeout"]);
  assert.equal(container.idleCheckFailures, 1);

  await container.onActivityExpired();
  assert.deepEqual(events, [
    "readDrainState:idle",
    "renewActivityTimeout",
    "readDrainState:idle",
    "destroy",
    "super.onActivityExpired",
  ]);
  assert.equal(container.idleCheckFailures, 2);
});

test("ReviewContainer onActivityExpired preserves active container during steady traffic beyond 40 minutes", async function () {
  const events = [];
  const storage = createStorage();
  const ctx = {
    storage,
    container: { running: true },
    async blockConcurrencyWhile(fn) {
      return fn();
    },
  };
  const container = new ReviewContainer(ctx, {});
  await container.onStart();
  await storage.put("container_last_activity_at_ms", Date.now() - 40 * 60 * 1000);

  const response = await container.fetch(new Request("https://container.invalid/api/v1/github_webhooks", {
    method: "POST",
    body: "{}",
  }));
  assert.equal(response.status, 200);
  const refreshedAt = await storage.get("container_last_activity_at_ms");
  assert.ok(Date.now() - refreshedAt < 5_000);

  container.readDrainState = async function (action) {
    events.push(`readDrainState:${action}`);
    return {
      container_running: true,
      admission_closed: false,
      queued: 0,
      running: 1,
      outstanding: 1,
    };
  };
  container.onRenewActivityTimeout = function () {
    events.push("renewActivityTimeout");
  };
  container.onDestroy = async function () {
    events.push("destroy");
    ctx.container.running = false;
  };
  container.onSuperActivityExpired = async function () {
    events.push("super.onActivityExpired");
  };

  await container.onActivityExpired();
  assert.deepEqual(events, ["readDrainState:idle", "renewActivityTimeout"]);
  assert.equal(ctx.container.running, true);
});

test("ReviewContainer onActivityExpired destroys stuck draining container after 15m without traffic persisted across DO restart", async function () {
  const events = [];
  const storage = createStorage({ container_last_activity_at_ms: Date.now() - 15 * 60 * 1000 });
  const ctx = {
    storage,
    container: { running: true },
    async blockConcurrencyWhile(fn) {
      return fn();
    },
  };
  const container = new ReviewContainer(ctx, {});
  container.readDrainState = async function (action) {
    events.push(`readDrainState:${action}`);
    return {
      container_running: true,
      admission_closed: false,
      queued: 0,
      running: 1,
      outstanding: 1,
    };
  };
  container.onRenewActivityTimeout = function () {
    events.push("renewActivityTimeout");
  };
  container.onDestroy = async function () {
    events.push("destroy");
    ctx.container.running = false;
  };
  container.onSuperActivityExpired = async function () {
    events.push("super.onActivityExpired");
  };

  await container.onActivityExpired();
  assert.deepEqual(events, ["readDrainState:idle", "destroy", "super.onActivityExpired"]);
  assert.equal(ctx.container.running, false);
});

test("ReviewContainer persists and clears container_last_activity_at_ms across lifecycle transitions", async function () {
  const storage = createStorage();
  const ctx = {
    storage,
    container: { running: true },
    async blockConcurrencyWhile(fn) {
      return fn();
    },
  };
  const container = new ReviewContainer(ctx, {});
  await container.onStart();
  const startedAt = await storage.get("container_last_activity_at_ms");
  assert.equal(typeof startedAt, "number");

  await storage.put("container_last_activity_at_ms", startedAt - 10_000);
  await container.fetch(new Request("https://container.invalid/"));
  const updatedAt = await storage.get("container_last_activity_at_ms");
  assert.ok(updatedAt >= startedAt);

  container.readDrainState = async function () {
    return {
      container_running: true,
      admission_closed: true,
      queued: 0,
      running: 0,
      outstanding: 0,
    };
  };
  await container.onActivityExpired();
  assert.equal(await storage.get("container_last_activity_at_ms"), undefined);

  await container.onStart();
  assert.equal(typeof await storage.get("container_last_activity_at_ms"), "number");
  container.readDrainState = async function () {
    return { container_running: false };
  };
  await container.onActivityExpired();
  assert.equal(await storage.get("container_last_activity_at_ms"), undefined);

  await container.onStart();
  assert.equal(typeof await storage.get("container_last_activity_at_ms"), "number");
  await container.onStop({ exitCode: 0, reason: "exit" });
  assert.equal(await storage.get("container_last_activity_at_ms"), undefined);
});

test("ReviewContainer onActivityExpired backs off via renewActivityTimeout when destroy or stop throws", async function () {
  // Stuck drain termination failure
  {
    const events = [];
    const ctx = {
      storage: createStorage({ container_last_activity_at_ms: Date.now() - 16 * 60 * 1000 }),
      container: { running: true },
      async blockConcurrencyWhile(fn) { return fn(); },
    };
    const container = new ReviewContainer(ctx, {});
    container.readDrainState = async function () {
      events.push("readDrainState");
      return {
        container_running: true,
        admission_closed: false,
        queued: 0,
        running: 1,
        outstanding: 1,
      };
    };
    container.onDestroy = async function () {
      events.push("destroy");
      throw new Error("destroy failed");
    };
    container.onRenewActivityTimeout = function () {
      events.push("renewActivityTimeout");
    };
    await container.onActivityExpired();
    assert.deepEqual(events, ["readDrainState", "destroy", "renewActivityTimeout"]);
  }

  // Repeated idle check failure termination error
  {
    const events = [];
    const ctx = {
      storage: createStorage({ container_last_activity_at_ms: Date.now() }),
      container: { running: true },
      async blockConcurrencyWhile(fn) { return fn(); },
    };
    const container = new ReviewContainer(ctx, {});
    container.readDrainState = async function () {
      events.push("readDrainState");
      throw new Error("unavailable");
    };
    container.onDestroy = async function () {
      events.push("destroy");
      throw new Error("destroy failed");
    };
    container.onRenewActivityTimeout = function () {
      events.push("renewActivityTimeout");
    };
    await container.onActivityExpired();
    await container.onActivityExpired();
    assert.deepEqual(events, [
      "readDrainState",
      "renewActivityTimeout",
      "readDrainState",
      "destroy",
      "renewActivityTimeout",
    ]);
  }

  // Normal idle shutdown super.onActivityExpired error does not increment idleCheckFailures
  {
    const events = [];
    const ctx = {
      storage: createStorage({ container_last_activity_at_ms: Date.now() }),
      container: { running: true },
      async blockConcurrencyWhile(fn) { return fn(); },
    };
    const container = new ReviewContainer(ctx, {});
    container.readDrainState = async function () {
      events.push("readDrainState");
      return {
        container_running: true,
        admission_closed: true,
        queued: 0,
        running: 0,
        outstanding: 0,
      };
    };
    container.onSuperActivityExpired = async function () {
      events.push("super.onActivityExpired");
      throw new Error("stop failed");
    };
    container.onRenewActivityTimeout = function () {
      events.push("renewActivityTimeout");
    };
    await container.onActivityExpired();
    assert.deepEqual(events, ["readDrainState", "super.onActivityExpired", "renewActivityTimeout"]);
    assert.equal(container.idleCheckFailures, 0);
  }
});

test("ReviewServiceContainer initializes defaultPort and sleepAfter from runtime.json", function () {
  const container = new ReviewServiceContainer({}, {});
  assert.equal(container.defaultPort, Number(runtimeConfig.PORT));
  assert.equal(container.sleepAfter, runtimeConfig.CONTAINER_SLEEP_AFTER);
});
