import assert from "node:assert/strict";
import { registerHooks } from "node:module";
import test from "node:test";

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
          }
        `,
      };
    }
    return nextLoad(url, context);
  },
});

const { ReviewContainer } = await import("../worker/container.js");
const { default: reviewServiceWorker, ReviewService } = await import("../service/index.js");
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

  const healthRequest = new Request("https://service.invalid/health", { method: "GET" });
  const httpResponse = await reviewServiceWorker.fetch(healthRequest, env);

  assert.equal(httpResponse, expectedResponse);
  assert.deepEqual(calls, [
    "getByName:review-service",
    "container.fetch",
    "getByName:review-service",
    "container.fetch",
  ]);
  assert.deepEqual(forwardedRequests, [webhookRequest, healthRequest]);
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
