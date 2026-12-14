import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { createHmac } from "node:crypto";
import { once } from "node:events";
import http from "node:http";
import test from "node:test";
import { promisify } from "node:util";

let routeRequest;
let createPrAgentEnvironment;
let signReviewSettings;
const execFileAsync = promisify(execFile);

try {
  ({ routeRequest } = await import("../worker/router.js"));
} catch {}

try {
  ({ createPrAgentEnvironment, signReviewSettings } = await import("../worker/configuration.js"));
} catch {}

function createEnvironment(forwardedRequests) {
  return {
    REVIEW_SERVICE_MODE: "legacy",
    PR_AGENT: {
      getByName(name) {
        assert.equal(name, "github-app");
        return {
          async fetch(request) {
            forwardedRequests.push(request);
            return new Response("proxied", { status: 202 });
          },
        };
      },
    },
  };
}

test("health does not start the review container", async function () {
  assert.equal(typeof routeRequest, "function");

  const forwardedRequests = [];
  const response = await routeRequest(
    new Request("https://reviewer.example/health"),
    createEnvironment(forwardedRequests),
  );

  assert.equal(response.status, 200);
  assert.deepEqual(await response.json(), { status: "ok" });
  assert.equal(forwardedRequests.length, 0);
});

test("webhooks reach the Go review container", async function () {
  assert.equal(typeof routeRequest, "function");

  const forwardedRequests = [];
  const environment = createEnvironment(forwardedRequests);
  environment.GITHUB_WEBHOOK_SECRET = testWebhookSecret; // gitleaks:allow
  environment.REPLAY_QUEUE = {
    getByName(name) {
      assert.equal(name, "webhook-replays");
      return {
        async fetch() {
          return Response.json({ queued: true });
        },
      };
    },
  };

  const response = await routeRequest(signedWebhookRequest(), environment);

  assert.equal(response.status, 202);
  assert.equal(forwardedRequests.length, 1);
});

test("disabled or invalid REVIEW_SERVICE_MODE returns 503 without enqueuing or waking the container", async function () {
  for (const mode of ["disabled", "", "unknown", undefined]) {
    const events = [];
    const queued = [];
    const environment = createForwardingEnvironment(events, queued);
    if (mode === undefined) {
      delete environment.REVIEW_SERVICE_MODE;
    } else {
      environment.REVIEW_SERVICE_MODE = mode;
    }

    const webhookResponse = await routeRequest(signedWebhookRequest(), environment);
    assert.equal(webhookResponse.status, 503, `webhook mode ${String(mode)}`);
    assert.equal(await webhookResponse.text(), "review service is disabled");

    const rootResponse = await routeRequest(new Request("https://reviewer.example/"), environment);
    assert.equal(rootResponse.status, 503, `root mode ${String(mode)}`);
    assert.deepEqual(events, []);
    assert.equal(queued.length, 0);
  }
});

test("unknown paths return 404 and wrong methods return 405 without waking the container", async function () {
  const events = [];
  const queued = [];
  const environment = createForwardingEnvironment(events, queued);

  for (const path of ["/favicon.ico", "/robots.txt", "/internal/v1/reassessments", "/getConfiguration"]) {
    const response = await routeRequest(new Request(`https://reviewer.example${path}`), environment);
    assert.equal(response.status, 404, path);
  }

  const wrongWebhookMethod = await routeRequest(
    new Request("https://reviewer.example/api/v1/github_webhooks", { method: "GET" }),
    environment,
  );
  assert.equal(wrongWebhookMethod.status, 405);

  const wrongRootMethod = await routeRequest(
    new Request("https://reviewer.example/", { method: "POST" }),
    environment,
  );
  assert.equal(wrongRootMethod.status, 405);

  const wrongHealthMethod = await routeRequest(
    new Request("https://reviewer.example/health", { method: "POST" }),
    environment,
  );
  assert.equal(wrongHealthMethod.status, 405);

  assert.deepEqual(events, []);
  assert.equal(queued.length, 0);
});

test("unsigned webhook without delivery id returns 401 before delivery check", async function () {
  const events = [];
  const queued = [];
  const response = await routeRequest(
    new Request("https://reviewer.example/api/v1/github_webhooks", {
      method: "POST",
      body: "{}",
    }),
    createForwardingEnvironment(events, queued),
  );

  assert.equal(response.status, 401);
  assert.deepEqual(events, []);
  assert.equal(queued.length, 0);
});

test("signed webhook without delivery id returns 400 without forwarding or enqueuing", async function () {
  const events = [];
  const queued = [];
  const body = "{}";
  const response = await routeRequest(
    new Request("https://reviewer.example/api/v1/github_webhooks", {
      method: "POST",
      body,
      headers: {
        "content-type": "application/json",
        "x-github-event": "ping",
        "x-hub-signature-256": signBody(body),
      },
    }),
    createForwardingEnvironment(events, queued),
  );

  assert.equal(response.status, 400);
  assert.deepEqual(events, []);
  assert.equal(queued.length, 0);
});

test("signed webhook with whitespace headers or malformed JSON returns 400 without waking container", async function () {
  const invalidCases = [
    {
      name: "whitespace delivery id",
      body: "{}",
      headers: {
        "content-type": "application/json",
        "x-github-event": "pull_request",
        "x-github-delivery": "   ",
      },
      expectedText: "missing delivery id",
    },
    {
      name: "missing event header",
      body: "{}",
      headers: {
        "content-type": "application/json",
        "x-github-delivery": "delivery-missing-event",
      },
      expectedText: "missing event type",
    },
    {
      name: "whitespace event header",
      body: "{}",
      headers: {
        "content-type": "application/json",
        "x-github-event": "  \t ",
        "x-github-delivery": "delivery-blank-event",
      },
      expectedText: "missing event type",
    },
    {
      name: "malformed JSON on pull_request",
      body: "{invalid-json",
      headers: {
        "content-type": "application/json",
        "x-github-event": "pull_request",
        "x-github-delivery": "delivery-bad-pr-json",
      },
      expectedText: "malformed payload",
    },
    {
      name: "malformed JSON on issue_comment",
      body: "not json",
      headers: {
        "content-type": "application/json",
        "x-github-event": "issue_comment",
        "x-github-delivery": "delivery-bad-comment-json",
      },
      expectedText: "malformed payload",
    },
    {
      name: "malformed JSON on application/json ping",
      body: "{broken",
      headers: {
        "content-type": "application/json; charset=utf-8",
        "x-github-event": "ping",
        "x-github-delivery": "delivery-bad-ping-json",
      },
      expectedText: "malformed payload",
    },
  ];

  for (const testCase of invalidCases) {
    const events = [];
    const queued = [];
    const response = await routeRequest(
      new Request("https://reviewer.example/api/v1/github_webhooks", {
        method: "POST",
        body: testCase.body,
        headers: {
          ...testCase.headers,
          "x-hub-signature-256": signBody(testCase.body),
        },
      }),
      createForwardingEnvironment(events, queued),
    );

    assert.equal(response.status, 400, testCase.name);
    assert.equal(await response.text(), testCase.expectedText, testCase.name);
    assert.deepEqual(events, [], testCase.name);
    assert.equal(queued.length, 0, testCase.name);
  }
});

// GitHub delivers a webhook once and never redelivers a failure on its own.
// One live container outage answered 500 to 33 deliveries, and each affected
// pull request was left with a required check that simply never appeared,
// blocked with nothing a person could point at. A delivery the container
// cannot take is queued and GitHub is answered 202, because the worker now
// owns it.
const testWebhookSecret = "test-webhook-secret"; // gitleaks:allow

function signBody(body) {
  return "sha256=" + createHmac("sha256", testWebhookSecret).update(body).digest("hex"); // gitleaks:allow
}

function createFailingEnvironment(mode, queued) {
  return {
    REVIEW_SERVICE_MODE: "legacy",
    GITHUB_WEBHOOK_SECRET: testWebhookSecret, // gitleaks:allow
    PR_AGENT: {
      getByName() {
        return {
          async fetch() {
            if (mode === "throw") {
              throw new Error("There is no container instance that can be provided");
            }
            return new Response("no container", { status: 500 });
          },
        };
      },
    },
    REPLAY_QUEUE: {
      getByName(name) {
        assert.equal(name, "webhook-replays");
        return {
          async fetch(request) {
            queued.push(await request.json());
            return Response.json({ queued: true });
          },
        };
      },
    },
  };
}

function signedWebhookRequest(signature) {
  const body = JSON.stringify({ action: "opened", pull_request: { head: { sha: "e6949cd" } } });
  return new Request("https://reviewer.example/api/v1/github_webhooks", {
    body,
    method: "POST",
    headers: {
      "content-type": "application/json",
      "x-github-event": "pull_request",
      "x-github-delivery": "delivery-lost-1",
      "x-hub-signature-256": signature ?? signBody(body),
    },
  });
}

test("a delivery the container fetch throws on is queued and GitHub answered 202", async function () {
  const queued = [];
  const response = await routeRequest(signedWebhookRequest(), createFailingEnvironment("throw", queued));

  assert.equal(response.status, 202);
  assert.equal(queued.length, 1);
  assert.equal(queued[0].id, "delivery-lost-1");
  assert.equal(queued[0].path, "/api/v1/github_webhooks");
  assert.match(queued[0].headers["x-hub-signature-256"], /^sha256=/);
  assert.match(queued[0].body, /opened/);
});

// The signature is normally checked by the Go service, which is exactly the
// part that is unavailable when the queue is in play. An unverified queue
// would let anyone fill the replay store with forged bodies during an outage.
test("a forged delivery is refused during an outage and queues nothing", async function () {
  const queued = [];
  const response = await routeRequest(
    signedWebhookRequest("sha256=" + "0".repeat(64)),
    createFailingEnvironment("throw", queued),
  );

  assert.equal(response.status, 401);
  assert.equal(queued.length, 0);
});

test("a delivery answered 500 or 502 is queued for replay without settling", async function () {
  for (const status of [500, 502]) {
    const replayActions = [];
    const environment = createFailingEnvironment("status500", []);
    environment.PR_AGENT = {
      getByName() {
        return {
          async fetch() {
            return new Response("upstream failure", { status });
          },
        };
      },
    };
    environment.REPLAY_QUEUE = {
      getByName(name) {
        assert.equal(name, "webhook-replays");
        return {
          async fetch(request) {
            replayActions.push(new URL(request.url).pathname);
            return Response.json({ queued: true });
          },
        };
      },
    };

    const response = await routeRequest(signedWebhookRequest(), environment);

    assert.equal(response.status, 202, `status ${status}`);
    assert.deepEqual(await response.json(), {
      status: "queued for replay",
      deliveryId: "delivery-lost-1",
    });
    assert.deepEqual(replayActions, ["/enqueue"], `status ${status} must not settle`);
  }
});

test("a durable queue failure prevents review admission", async function () {
  let forwarded = false;
  const environment = createFailingEnvironment("throw", []);
  environment.REPLAY_QUEUE = {
    getByName() {
      return {
        async fetch() {
          return new Response("unavailable", { status: 503 });
        },
      };
    },
  };
  environment.PR_AGENT = {
    getByName() {
      return {
        async fetch() {
          forwarded = true;
          return new Response("accepted", { status: 202 });
        },
      };
    },
  };

  const response = await routeRequest(signedWebhookRequest(), environment);

  assert.equal(response.status, 503);
  assert.equal(forwarded, false);
});

test("another webhook request settles a queued delivery after service completion", async function () {
  const deliveries = new Map();
  const environment = createFailingEnvironment("throw", []);
  environment.REPLAY_QUEUE = {
    getByName() {
      return {
        async fetch(request) {
          const entry = await request.json();
          if (new URL(request.url).pathname === "/enqueue") {
            if (!deliveries.has(entry.id)) {
              deliveries.set(entry.id, entry);
            }
          } else {
            deliveries.delete(entry.id);
          }
          return Response.json({ id: entry.id });
        },
      };
    },
  };
  let reviewComplete = false;
  environment.PR_AGENT = {
    getByName() {
      return {
        async fetch() {
          if (reviewComplete) {
            return new Response("accepted", {
              status: 202,
              headers: { "X-Pr-Agent-Delivery-State": "settled" },
            });
          }
          return new Response("accepted", {
            status: 202,
            headers: { "X-Pr-Agent-Delivery-State": "pending" },
          });
        },
      };
    },
  };

  const pending = await routeRequest(signedWebhookRequest(), environment);
  assert.equal(pending.status, 202);
  assert.equal(deliveries.get("delivery-lost-1")?.body.includes("opened"), true);

  reviewComplete = true;
  const settled = await routeRequest(signedWebhookRequest(), environment);
  assert.equal(settled.status, 202);
  assert.equal(deliveries.has("delivery-lost-1"), false);
});

// createForwardingEnvironment answers every forward and records that it
// happened, with a replay queue bound so a test can prove a delivery did not
// reach it. Without the binding, a queued delivery would fail on the missing
// binding and read as some other fault.
function createForwardingEnvironment(events, queued) {
  return {
    REVIEW_SERVICE_MODE: "legacy",
    GITHUB_WEBHOOK_SECRET: testWebhookSecret, // gitleaks:allow
    PR_AGENT: {
      getByName(name) {
        assert.equal(name, "github-app");
        return {
          async fetch() {
            events.push("forward");
            return new Response("proxied", { status: 202 });
          },
        };
      },
    },
    REPLAY_QUEUE: {
      getByName(name) {
        assert.equal(name, "webhook-replays");
        return {
          async fetch(request) {
            (queued ?? []).push(await request.json());
            events.push("enqueue");
            return Response.json({ queued: true });
          },
        };
      },
    },
  };
}

function labeledWebhookRequest(action, labelName, signature) {
  const body = JSON.stringify({
    action,
    label: { name: labelName },
    pull_request: { draft: false, head: { sha: "e6949cd" } },
  });
  return new Request("https://reviewer.example/api/v1/github_webhooks", {
    body,
    method: "POST",
    headers: {
      "content-type": "application/json",
      "x-github-event": "pull_request",
      "x-github-delivery": "delivery-label-1",
      "x-hub-signature-256": signature ?? signBody(body),
    },
  });
}

test("a forcing label is forwarded like any other delivery", async function () {
  const cases = [
    ["labeled", "test-review-agent-rerun"],
    ["labeled", "needs-review"],
    ["synchronize", ""],
    ["opened", ""],
    ["reopened", ""],
    ["ready_for_review", ""],
  ];

  for (const [action, labelName] of cases) {
    const events = [];
    const queued = [];

    const response = await routeRequest(
      labeledWebhookRequest(action, labelName),
      createForwardingEnvironment(events, queued),
    );

    assert.equal(response.status, 202, `${action} ${labelName}`);
    assert.deepEqual(events, ["enqueue", "forward"]);
    assert.equal(queued.length, 1, `${action} ${labelName} was not stored before forwarding`);
  }
});

test("GET / forwards readiness to the review container without authentication", async function () {
  const events = [];
  const environment = createForwardingEnvironment(events, []);
  const response = await routeRequest(new Request("https://reviewer.example/"), environment);
  assert.equal(response.status, 202);
  assert.deepEqual(events, ["forward"]);
});

test("ignored webhook events return 202 without enqueuing or waking the container", async function () {
  const ignoredCases = [
    ["ping", {}],
    ["check_run", { action: "completed" }],
    ["check_suite", { action: "completed" }],
    ["push", { ref: "refs/heads/main" }],
    ["pull_request", { action: "closed" }],
    ["pull_request", { action: "edited" }],
    ["pull_request", { action: "assigned" }],
    ["pull_request", { action: "unlabeled", label: { name: "test-review-agent-rerun" } }],
    [
      "issue_comment",
      {
        action: "created",
        issue: { number: 12 },
        comment: { body: "@goodkind-io-pr-agent please review", user: { login: "alice", type: "User" } },
      },
    ],
    [
      "issue_comment",
      {
        action: "created",
        issue: { number: 12, pull_request: { url: "https://api.github.com/repos/o/r/pulls/12" } },
        comment: { body: "looks good to me", user: { login: "alice", type: "User" } },
      },
    ],
    [
      "issue_comment",
      {
        action: "created",
        issue: { number: 12, pull_request: { url: "https://api.github.com/repos/o/r/pulls/12" } },
        comment: { body: "@goodkind-io-pr-agent", user: { login: "goodkind-io-pr-agent[bot]", type: "Bot" } },
      },
    ],
    [
      "issue_comment",
      {
        action: "edited",
        issue: { number: 12, pull_request: { url: "https://api.github.com/repos/o/r/pulls/12" } },
        comment: { body: "@goodkind-io-pr-agent", user: { login: "alice", type: "User" } },
      },
    ],
  ];

  for (const [eventType, payload] of ignoredCases) {
    const events = [];
    const queued = [];
    const body = JSON.stringify(payload);
    const response = await routeRequest(
      new Request("https://reviewer.example/api/v1/github_webhooks", {
        method: "POST",
        body,
        headers: {
          "content-type": "application/json",
          "x-github-event": eventType,
          "x-github-delivery": `ignored-${eventType}`,
          "x-hub-signature-256": signBody(body),
        },
      }),
      createForwardingEnvironment(events, queued),
    );
    assert.equal(response.status, 202, `${eventType} ${body}`);
    assert.deepEqual(await response.json(), { status: "ignored", event: eventType });
    assert.deepEqual(events, [], `${eventType} ${body}`);
    assert.equal(queued.length, 0, `${eventType} ${body}`);
  }
});

test("pull request issue_comment mentioning the bot from a human is forwarded", async function () {
  const events = [];
  const queued = [];
  const body = JSON.stringify({
    action: "created",
    issue: { number: 42, pull_request: { url: "https://api.github.com/repos/o/r/pulls/42" } },
    sender: { login: "alice", type: "User" },
    comment: {
      body: "Hey @goodkind-io-pr-agent, please re-review this.",
      user: { login: "alice", type: "User" },
    },
  });
  const response = await routeRequest(
    new Request("https://reviewer.example/api/v1/github_webhooks", {
      method: "POST",
      body,
      headers: {
        "content-type": "application/json",
        "x-github-event": "issue_comment",
        "x-github-delivery": "comment-mention-1",
        "x-hub-signature-256": signBody(body),
      },
    }),
    createForwardingEnvironment(events, queued),
  );
  assert.equal(response.status, 202);
  assert.deepEqual(events, ["enqueue", "forward"]);
  assert.equal(queued.length, 1);
});

test("failed container response body is canceled before returning synthetic 202", async function () {
  let bodyCanceled = false;
  const queued = [];
  const environment = createFailingEnvironment("status500", queued);
  environment.PR_AGENT = {
    getByName() {
      return {
        async fetch() {
          const stream = new ReadableStream({
            start(controller) {
              controller.enqueue(new TextEncoder().encode("container unavailable"));
            },
            cancel() {
              bodyCanceled = true;
            },
          });
          return new Response(stream, { status: 503 });
        },
      };
    },
  };

  const response = await routeRequest(signedWebhookRequest(), environment);
  assert.equal(response.status, 202);
  assert.deepEqual(await response.json(), { status: "queued for replay", deliveryId: "delivery-lost-1" });
  assert.equal(bodyCanceled, true);
});

// The container reads its configuration once, at start, so a value corrected
// after it booted did not reach a running review. The worker attaches the
// current values to every delivery instead, and the service applies them once
// the signature on the body has verified.
//
// Only values that govern one review travel. A secret on every forwarded request
// would be a far worse trade than the staleness it fixed.
test("every forwarded delivery carries the review tuning values and no secret", async function () {
  const events = [];
  let forwarded = null;
  const queued = [];
  const environment = createForwardingEnvironment(events, queued);
  environment.GITHUB_PRIVATE_KEY = "a private key nobody may forward";
  environment.OPENAI_KEY = "a model key nobody may forward";
  environment.PR_AGENT = {
    getByName() {
      return {
        async fetch(request) {
          forwarded = request;
          events.push("forward");
          return new Response("proxied", { status: 202 });
        },
      };
    },
  };

  const response = await routeRequest(labeledWebhookRequest("opened", ""), environment);

  assert.equal(response.status, 202);
  assert.deepEqual(events, ["enqueue", "forward"]);
  assert.notEqual(forwarded.headers.get("X-Pr-Agent-Review-Settings"), null);
  const headerText = JSON.stringify([...forwarded.headers]);
  assert.doesNotMatch(headerText, /private key nobody may forward/);
  assert.doesNotMatch(headerText, /model key nobody may forward/);

  // The values carry their own signature, over themselves and the body, because
  // the webhook signature covers the body alone and says nothing about a header
  // travelling beside it.
  const expected = await signReviewSettings(
    testWebhookSecret, // gitleaks:allow
    forwarded.headers.get("X-Pr-Agent-Review-Settings"),
    await forwarded.clone().text(),
  );
  assert.equal(forwarded.headers.get("X-Pr-Agent-Review-Settings-Signature"), expected);
  assert.equal(queued[0].headers["X-Pr-Agent-Review-Settings"], forwarded.headers.get("X-Pr-Agent-Review-Settings"));
  assert.equal(queued[0].headers["X-Pr-Agent-Review-Settings-Signature"], expected);
});

// A sender must not be able to name its own tuning values by finding a worker
// that has none of its own. Both headers are stripped on every path, including
// the one where this worker sends nothing, so the only way in is the one that
// gets signed.
test("an inbound settings header is replaced by signed configuration", async function () {
  const events = [];
  let forwarded = null;
  const environment = createForwardingEnvironment(events, []);
  environment.PR_AGENT = {
    getByName() {
      return {
        async fetch(request) {
          forwarded = request;
          events.push("forward");
          return new Response("proxied", { status: 202 });
        },
      };
    },
  };

  const inbound = labeledWebhookRequest("opened", "");
  inbound.headers.set("X-Pr-Agent-Review-Settings", '{"minimum_importance":1,"chunk_timeout":"1ms"}');
  inbound.headers.set("X-Pr-Agent-Review-Settings-Signature", "sha256=" + "0".repeat(64));

  const response = await routeRequest(inbound, environment);

  assert.equal(response.status, 202);
  const settings = forwarded.headers.get("X-Pr-Agent-Review-Settings");
  assert.doesNotMatch(String(settings), /1ms/);
  assert.notEqual(forwarded.headers.get("X-Pr-Agent-Review-Settings-Signature"), null);
});

// A worker with no webhook secret cannot verify the GitHub signature.
test("a worker with no signing key rejects signed webhooks", async function () {
  const events = [];
  let forwarded = null;
  const environment = createForwardingEnvironment(events, []);
  environment.REVIEW_MIN_IMPORTANCE = "6";
  delete environment.GITHUB_WEBHOOK_SECRET;
  environment.PR_AGENT = {
    getByName() {
      return {
        async fetch(request) {
          forwarded = request;
          events.push("forward");
          return new Response("proxied", { status: 202 });
        },
      };
    },
  };

  const response = await routeRequest(signedWebhookRequest(), environment);

  assert.equal(response.status, 401);
  assert.equal(forwarded, null);
  assert.deepEqual(events, []);
});

// The metadata is built from a body nobody has verified and goes straight into
// a log line, so what a stranger puts in the payload must not be able to throw
// there. It once did, when a reader called a string method on the label.
//
// That reader is gone with the restart, so this asserts the narrowing where it
// is still observable: the line the worker logs carries a string for the label
// whatever the payload held.
test("a label name that is not a string reaches the log as a string", async function () {
  for (const labelName of [12345, 3.14, true, { nested: "object" }, ["array"]]) {
    const events = [];
    const logged = [];
    const realLog = console.log;
    console.log = function (line) {
      logged.push(line);
    };

    let response;
    try {
      response = await routeRequest(
        labeledWebhookRequest("labeled", labelName),
        createForwardingEnvironment(events, []),
      );
    } finally {
      console.log = realLog;
    }

    const where = `label ${JSON.stringify(labelName)}`;
    assert.equal(response.status, 202, where);
    assert.deepEqual(events, ["enqueue", "forward"], where);
    const forwarding = logged.find(function (line) {
      return line.includes('"message":"webhook forwarding"');
    });
    assert.ok(forwarding, `${where}: no forwarding line was logged`);
    assert.equal(JSON.parse(forwarding).label, "", where);
  }
});

test("health probe exits when the endpoint returns HTTP 200", async function (context) {
  const server = http.createServer(function handleRequest(_request, response) {
    response.writeHead(200);
    response.end();
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  context.after(function closeServer() {
    server.close();
  });

  const address = server.address();
  assert.notEqual(address, null);
  assert.notEqual(typeof address, "string");

  await execFileAsync("scripts/probe-health.sh", [], {
    env: {
      PATH: process.env.PATH ?? "",
      HEALTH_URL: `http://127.0.0.1:${address.port}/health`,
      MAX_ATTEMPTS: "1",
      RETRY_DELAY_SECONDS: "0",
    },
  });
});

test("an unlisted binding never reaches the Go service", function () {
  const environment = createPrAgentEnvironment({ UNLISTED_BINDING: "fixture" });

  assert.equal("UNLISTED_BINDING" in environment, false);
});
