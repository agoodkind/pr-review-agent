import runtime from "../../../runtime.json" with { type: "json" };
import {
  REVIEW_SETTINGS_HEADER,
  REVIEW_SETTINGS_SIGNATURE_HEADER,
  createReviewSettingsHeader,
  signReviewSettings,
} from "./configuration.js";
import { BUDGET_PATH, handleProviderBudget } from "./budget.js";
import { deliverySettled, entryFromDelivery, forwardFailed } from "./replaylogic.js";
import { isRecoveryTestEvent } from "./recovery-test.js";
import { SERVICE_LOG_PATH, handleServiceLogs, verifyServiceLogSignature } from "./servicelogs.js";
import {
  DEPLOYMENT_CONTROL_PATH,
  fetchActiveReviewService,
  handleDeploymentControl,
  interruptActiveReviewService,
  reviewServiceModeEnabled,
} from "./active-service.js";

export async function routeRequest(request, env) {
  const url = new URL(request.url);
  if (url.pathname === DEPLOYMENT_CONTROL_PATH) {
    return handleDeploymentControl(request, env);
  }
  if (url.pathname === "/health") {
    if (request.method !== "GET") {
      return new Response("method not allowed", { status: 405 });
    }
    return Response.json({ status: "ok" });
  }
  if (url.pathname === SERVICE_LOG_PATH) {
    return handleServiceLogs(request, env.GITHUB_WEBHOOK_SECRET);
  }
  if (url.pathname === BUDGET_PATH) {
    return handleProviderBudget(request, env, verifyServiceLogSignature);
  }

  if (url.pathname === "/api/v1/github_webhooks") {
    if (request.method !== "POST") {
      return new Response("method not allowed", { status: 405 });
    }
  } else if (url.pathname === "/") {
    if (request.method !== "GET") {
      return new Response("method not allowed", { status: 405 });
    }
  } else {
    return new Response("not found", { status: 404 });
  }

  if (!reviewServiceModeEnabled(env)) {
    return new Response("review service is disabled", { status: 503 });
  }

  if (url.pathname === "/") {
    try {
      return await fetchActiveReviewService(request, env);
    } catch (error) {
      console.error(JSON.stringify({ message: "readiness forward threw", error: String(error) }));
      return Response.json({ status: "container unavailable" }, { status: 500 });
    }
  }

  const body = await request.clone().text();
  const signature = request.headers.get("x-hub-signature-256") ?? "";
  if (!(await verifyServiceLogSignature(env.GITHUB_WEBHOOK_SECRET, body, signature))) {
    return new Response("invalid signature", { status: 401 });
  }

  const { metadata, payload, malformed } = parseWebhookDelivery(request, body);
  if (metadata.deliveryId.trim() === "") {
    return new Response("missing delivery id", { status: 400 });
  }
  if (metadata.eventType.trim() === "") {
    return new Response("missing event type", { status: 400 });
  }
  if (malformed) {
    return new Response("malformed payload", { status: 400 });
  }

  if (isRecoveryTestEvent(metadata.eventType, body)) {
    console.log(JSON.stringify({ message: "live interruption requested", deliveryId: metadata.deliveryId }));
    const interrupted = await interruptActiveReviewService(env);
    if (interrupted instanceof Response) {
      return interrupted;
    }
    console.log(JSON.stringify({ message: "live interruption completed", deliveryId: metadata.deliveryId }));
    return Response.json({ status: "interrupted for recovery test" });
  }

  const botLogin = stringField(env.GITHUB_BOT_LOGIN) || stringField(runtime.GITHUB_BOT_LOGIN);
  if (!shouldForwardWebhook(metadata.eventType, payload, botLogin)) {
    return Response.json({ status: "ignored", event: metadata.eventType }, { status: 202 });
  }

  console.log(JSON.stringify({ message: "webhook forwarding", ...metadata }));
  const forwarded = await withReviewSettings(request, body, env);

  const replayQueue = env.REPLAY_QUEUE.getByName("webhook-replays");
  try {
    const accepted = await enqueueForReplay(replayQueue, url.pathname, forwarded, body, metadata);
    if (!accepted) {
      return new Response("replay queue unavailable", { status: 503 });
    }
  } catch (error) {
    console.error(JSON.stringify({ message: "webhook queue unavailable", ...metadata, error: String(error) }));
    return new Response("replay queue unavailable", { status: 503 });
  }

  let response = null;
  try {
    response = await fetchActiveReviewService(forwarded, env);
  } catch (error) {
    console.error(JSON.stringify({ message: "webhook forward threw", ...metadata, error: String(error) }));
  }

  if (deliverySettled(response)) {
    await settleReplay(replayQueue, metadata.deliveryId);
  }
  if (forwardFailed(response)) {
    await response?.body?.cancel();
    return Response.json({ status: "queued for replay", deliveryId: metadata.deliveryId }, { status: 202 });
  }
  if (response === null) {
    return Response.json({ status: "container unavailable" }, { status: 500 });
  }

  console.log(JSON.stringify({ message: "webhook forwarded", ...metadata, status: response.status }));
  return response;
}

async function enqueueForReplay(queue, path, request, body, metadata) {
  const headers = {};
  for (const name of [
    "content-type",
    "x-github-event",
    "x-github-delivery",
    "x-hub-signature-256",
    REVIEW_SETTINGS_HEADER,
    REVIEW_SETTINGS_SIGNATURE_HEADER,
  ]) {
    const value = request.headers.get(name);
    if (value !== null) {
      headers[name] = value;
    }
  }
  const entry = entryFromDelivery(metadata.deliveryId, path, headers, body, Date.now());
  const response = await queue.fetch(new Request("https://replay/enqueue", {
    method: "POST",
    body: JSON.stringify(entry),
  }));
  const ok = response.ok;
  await response.body?.cancel();
  return ok;
}

async function settleReplay(queue, deliveryId) {
  try {
    const response = await queue.fetch(new Request("https://replay/settle", {
      method: "POST",
      body: JSON.stringify({ id: deliveryId }),
    }));
    if (!response.ok) {
      console.error(JSON.stringify({ message: "webhook settle failed", deliveryId, status: response.status }));
    }
    await response.body?.cancel();
  } catch (error) {
    console.error(JSON.stringify({ message: "webhook settle failed", deliveryId, error: String(error) }));
  }
}

async function withReviewSettings(request, body, env) {
  const forwarded = new Request(request);
  forwarded.headers.delete(REVIEW_SETTINGS_HEADER);
  forwarded.headers.delete(REVIEW_SETTINGS_SIGNATURE_HEADER);

  const settings = createReviewSettingsHeader();
  if (settings === "" || !env.GITHUB_WEBHOOK_SECRET) {
    return forwarded;
  }
  forwarded.headers.set(REVIEW_SETTINGS_HEADER, settings);
  forwarded.headers.set(
    REVIEW_SETTINGS_SIGNATURE_HEADER,
    await signReviewSettings(env.GITHUB_WEBHOOK_SECRET, settings, body),
  );
  return forwarded;
}

const SUPPORTED_PULL_REQUEST_ACTIONS = new Set([
  "opened",
  "synchronize",
  "reopened",
  "ready_for_review",
  "labeled",
]);

function stringField(value) {
  if (typeof value === "string") {
    return value;
  }
  return "";
}

function isBotUser(user, botLogin) {
  if (!user || typeof user !== "object") {
    return false;
  }
  const login = stringField(user.login).toLowerCase();
  const userType = stringField(user.type).toLowerCase();
  if (botLogin !== "" && login === botLogin.toLowerCase()) {
    return true;
  }
  if (userType === "bot") {
    return true;
  }
  return login.endsWith("[bot]");
}

function isLoginCharacter(code) {
  return (code >= 97 && code <= 122) || (code >= 48 && code <= 57) || code === 45 || code === 95;
}

function mentionsBot(body, botLogin) {
  if (typeof body !== "string" || typeof botLogin !== "string") {
    return false;
  }
  const login = botLogin.toLowerCase().replace(/\[bot\]$/, "");
  if (login === "") {
    return false;
  }
  const text = body.toLowerCase();
  const mention = "@" + login;
  let offset = 0;
  while (offset < text.length) {
    const index = text.indexOf(mention, offset);
    if (index < 0) {
      return false;
    }
    const end = index + mention.length;
    const beforeValid = index === 0 || !isLoginCharacter(text.charCodeAt(index - 1));
    const afterValid = end === text.length || !isLoginCharacter(text.charCodeAt(end));
    if (beforeValid && afterValid) {
      return true;
    }
    offset = end;
  }
  return false;
}

function shouldForwardWebhook(eventType, payload, botLogin) {
  if (!payload || typeof payload !== "object") {
    return false;
  }
  if (eventType === "pull_request") {
    return SUPPORTED_PULL_REQUEST_ACTIONS.has(stringField(payload.action));
  }
  if (eventType === "issue_comment") {
    if (stringField(payload.action) !== "created") {
      return false;
    }
    if (payload.issue?.pull_request === undefined || payload.issue?.pull_request === null) {
      return false;
    }
    if (isBotUser(payload.comment?.user, botLogin) || isBotUser(payload.sender, botLogin)) {
      return false;
    }
    return mentionsBot(payload.comment?.body, botLogin);
  }
  return false;
}

function parseWebhookDelivery(request, body) {
  const deliveryId = (request.headers.get("x-github-delivery") ?? "").trim();
  const eventType = (request.headers.get("x-github-event") ?? "").trim();
  const contentType = (request.headers.get("content-type") ?? "").toLowerCase();
  const expectsJson = eventType === "pull_request" ||
    eventType === "issue_comment" ||
    contentType.includes("application/json");
  if (!expectsJson) {
    return {
      metadata: { deliveryId, eventType, action: "", head: "", label: "" },
      payload: null,
      malformed: false,
    };
  }

  try {
    const payload = JSON.parse(body);
    if (payload === null || typeof payload !== "object" || Array.isArray(payload)) {
      return {
        metadata: { deliveryId, eventType, action: "invalid_json", head: "", label: "" },
        payload: null,
        malformed: true,
      };
    }
    return {
      metadata: {
        deliveryId,
        eventType,
        action: stringField(payload.action),
        head: eventType === "pull_request" ? stringField(payload.pull_request?.head?.sha) : "",
        label: eventType === "pull_request" ? stringField(payload.label?.name) : "",
      },
      payload,
      malformed: false,
    };
  } catch {
    return {
      metadata: { deliveryId, eventType, action: "invalid_json", head: "", label: "" },
      payload: null,
      malformed: true,
    };
  }
}
