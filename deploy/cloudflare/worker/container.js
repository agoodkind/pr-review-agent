import { Container } from "@cloudflare/containers";
import { containerLifecycleEvent, containerStoppedEvent } from "./lifecycle.js";
import { signServiceBody } from "./signature.js";

const HANDOFF_PAUSED = "review_handoff_paused";
const CONTAINER_LAST_ACTIVITY_AT = "container_last_activity_at_ms";
const MAX_IDLE_CHECK_FAILURES = 2;
const MAX_STUCK_DRAIN_MS = 15 * 60 * 1000;
const RUNTIME_CONFIG_CACHE_TTL_MS = 60 * 1000;

export class ReviewContainer extends Container {
  forwardingRequests = 0;
  idleCheckFailures = 0;
  runtimeConfigCachedAtMs = 0;

  async syncLastActivityAt() {
    let lastActivityAt = await this.ctx.storage.get(CONTAINER_LAST_ACTIVITY_AT);
    if (lastActivityAt === undefined) {
      lastActivityAt = Date.now();
      await this.ctx.storage.put(CONTAINER_LAST_ACTIVITY_AT, lastActivityAt);
    }
    return lastActivityAt;
  }

  async refreshRuntimeConfiguration(force = false) {
    if (!this.env.RUNTIME_CONFIGURATION) {
      return;
    }
    const now = Date.now();
    if (!force && this.runtimeConfigCachedAtMs !== 0 &&
        now - this.runtimeConfigCachedAtMs < RUNTIME_CONFIG_CACHE_TTL_MS) {
      return;
    }
    this.configureRuntime(await this.env.RUNTIME_CONFIGURATION.getConfiguration());
    this.runtimeConfigCachedAtMs = Date.now();
  }

  async fetch(request) {
    this.forwardingRequests += 1;
    try {
      if (await this.ctx.storage.get(HANDOFF_PAUSED) === true) {
        return new Response("review work is paused for deployment", { status: 503 });
      }
      await this.ctx.storage.put(CONTAINER_LAST_ACTIVITY_AT, Date.now());
      await this.refreshRuntimeConfiguration();
      return await super.fetch(request);
    } finally {
      this.forwardingRequests -= 1;
    }
  }

  async handoffStatus() {
    const paused = await this.ctx.storage.get(HANDOFF_PAUSED) === true;
    return { container_running: this.ctx.container.running, paused,
      forwarding_requests: this.forwardingRequests };
  }

  async pauseForHandoff() {
    await this.ctx.storage.put(HANDOFF_PAUSED, true);
  }

  async readiness() {
    if (await this.ctx.storage.get(HANDOFF_PAUSED) === true) {
      return new Response("review service is paused for deployment", { status: 503 });
    }
    if (!this.ctx.container.running) {
      return new Response("review service is stopped", { status: 503 });
    }
    await this.refreshRuntimeConfiguration();
    try {
      return await this.ctx.container.getTcpPort(this.defaultPort).fetch(new Request("http://container/", {
        signal: AbortSignal.timeout(5000),
      }));
    } catch {
      return new Response("review service health is unavailable", { status: 503 });
    }
  }

  async stopForHandoff() {
    await this.pauseForHandoff();
    if (this.forwardingRequests > 0) {
      return this.handoffStatus();
    }
    const result = await this.ctx.blockConcurrencyWhile(async () => {
      try {
        const state = await this.readDrainState("begin");
        if (state.container_running && state.admission_closed && state.outstanding === 0 && this.forwardingRequests === 0) {
          await this.destroy();
        }
        return { ok: true, state: await this.handoffStatus() };
      } catch (error) {
        return { ok: false, error };
      }
    });
    if (!result.ok) {
      throw result.error;
    }
    return result.state;
  }

  configureRuntime(configuration) {
    if (!configuration || !Number.isInteger(configuration.port) || configuration.port < 1 ||
        configuration.port > 65535 || typeof configuration.sleepAfter !== "string" ||
        configuration.sleepAfter === "" || !configuration.environment ||
        typeof configuration.environment !== "object" || Array.isArray(configuration.environment) ||
        Object.values(configuration.environment).some(function (value) { return typeof value !== "string"; })) {
      throw new Error("review service requires a valid runtime configuration");
    }
    this.envVars = configuration.environment;
    this.defaultPort = configuration.port;
    this.sleepAfter = configuration.sleepAfter;
  }

  async readDrainState(action) {
    if (!this.ctx.container.running) {
      return { container_running: false };
    }
    await this.refreshRuntimeConfiguration();
    const secret = this.envVars.GITHUB_WEBHOOK_SECRET; // gitleaks:allow
    if (typeof secret !== "string" || secret === "" || !this.defaultPort) {
      throw new Error("review service requires runtime configuration before reading drain state");
    }
    const body = JSON.stringify({ action });
    const signature = await signServiceBody(secret, body);
    let response;
    try {
      response = await this.ctx.container.getTcpPort(this.defaultPort).fetch(new Request("http://container/internal/v1/drain", {
        method: "POST", headers: { "Content-Type": "application/json", "X-Pr-Agent-Drain-Signature": signature },
        body, signal: AbortSignal.timeout(5000),
      }));
    } catch {
      if (!this.ctx.container.running) {
        return { container_running: false };
      }
      throw new Error("review service drain state is unavailable");
    }
    if (!response.ok) {
      throw new Error(`review service drain state returned HTTP ${response.status}`);
    }
    const state = await response.json();
    if (typeof state.admission_closed !== "boolean" ||
        [state.queued, state.running, state.outstanding].some(function (value) { return !Number.isSafeInteger(value) || value < 0; }) ||
        state.queued + state.running !== state.outstanding) {
      throw new Error("review service returned invalid drain state");
    }
    return { container_running: true, admission_closed: state.admission_closed,
      queued: state.queued, running: state.running, outstanding: state.outstanding };
  }

  async drain(action) {
    if (action !== "begin" && action !== "status" && action !== "restart") {
      throw new Error("drain action must be begin, status, or restart");
    }
    const result = await this.ctx.blockConcurrencyWhile(async () => {
      try {
        if (action === "begin") {
          await this.pauseForHandoff();
        }
        const state = await this.readDrainState(action === "restart" ? "status" : action);
        if (action === "restart" && this.forwardingRequests === 0) {
          if (state.container_running && state.admission_closed && state.outstanding === 0) {
            await this.destroy();
            if (this.ctx.container.running) {
              throw new Error("review service has not stopped");
            }
            await this.ctx.storage.delete(HANDOFF_PAUSED);
            return { ok: true, state: { container_running: false } };
          }
          if (!state.container_running || (!state.admission_closed && state.outstanding === 0)) {
            await this.ctx.storage.delete(HANDOFF_PAUSED);
          }
        }
        return { ok: true, state };
      } catch (error) {
        return { ok: false, error };
      }
    });
    if (!result.ok) {
      throw result.error;
    }
    return result.state;
  }

  async interruptForRecoveryTest() {
    await this.destroy();
  }

  async onStart() {
    await this.ctx.storage.put(CONTAINER_LAST_ACTIVITY_AT, Date.now());
    this.idleCheckFailures = 0;
    console.log(containerLifecycleEvent("container started"));
  }

  async onStop(params) {
    await this.ctx.storage.delete(CONTAINER_LAST_ACTIVITY_AT);
    this.idleCheckFailures = 0;
    console.log(containerStoppedEvent(params));
  }

  async onActivityExpired() {
    await this.ctx.blockConcurrencyWhile(async () => {
      let state;
      try {
        state = await this.readDrainState("idle");
        this.idleCheckFailures = 0;
      } catch {
        this.idleCheckFailures += 1;
        if (this.forwardingRequests === 0 && this.idleCheckFailures >= MAX_IDLE_CHECK_FAILURES) {
          console.error(containerLifecycleEvent("container idle check failed repeatedly; destroying unresponsive container", {
            failures: this.idleCheckFailures,
          }));
          try {
            await this.destroy();
            await super.onActivityExpired();
          } catch (error) {
            console.error(containerLifecycleEvent("unresponsive container termination failed; backing off", {
              failures: this.idleCheckFailures,
              error: String(error),
            }));
            this.renewActivityTimeout();
          }
          return;
        }
        this.renewActivityTimeout();
        console.error(containerLifecycleEvent("container idle check failed; preserving running service", {
          failures: this.idleCheckFailures,
        }));
        return;
      }
      if (!state.container_running) {
        await this.ctx.storage.delete(CONTAINER_LAST_ACTIVITY_AT);
        return;
      }
      if (!state.admission_closed || state.outstanding > 0) {
        const lastActivityAt = await this.syncLastActivityAt();
        const idleMs = Date.now() - lastActivityAt;
        if (this.forwardingRequests === 0 && idleMs >= MAX_STUCK_DRAIN_MS) {
          console.error(containerLifecycleEvent("container drain stuck past max idle duration; destroying container", {
            idleMs,
            maxStuckDrainMs: MAX_STUCK_DRAIN_MS,
          }));
          try {
            await this.destroy();
            await super.onActivityExpired();
          } catch (error) {
            console.error(containerLifecycleEvent("stuck container termination failed; backing off", {
              error: String(error),
            }));
            this.renewActivityTimeout();
          }
          return;
        }
        this.renewActivityTimeout();
        return;
      }
      console.log(containerLifecycleEvent("container idle timer expired", { sleepAfter: this.sleepAfter }));
      await this.ctx.storage.delete(CONTAINER_LAST_ACTIVITY_AT);
      try {
        await super.onActivityExpired();
      } catch (error) {
        console.error(containerLifecycleEvent("container idle shutdown failed; backing off", {
          error: String(error),
        }));
        this.renewActivityTimeout();
      }
    });
  }

  onError(error) {
    console.error(containerLifecycleEvent("container error", { error: String(error) }));
    return error;
  }
}
