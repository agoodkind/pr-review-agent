import assert from "node:assert/strict";
import test from "node:test";

const { ACCESS_JWT_HEADER, CLOUDFLARE_API, handleLogQuery, queryPath } = await import(
  "../logs/worker.js"
);

const ACCOUNT = "ee7d7ca7d611ef8c2a07885e8362de0c";
const TEAM_DOMAIN = "fixture-team.cloudflareaccess.com";
const AUDIENCE = "fixture-audience";
const KEY_ID = "fixture-key";
const NOW_MS = Date.UTC(2026, 11, 7, 6, 0, 0);
const SIGNATURE_ALGORITHM = { name: "RSASSA-PKCS1-v1_5", hash: "SHA-256" };

const ENV = {
  ACCOUNT_ID: ACCOUNT,
  SCRIPT: "agoodkind-nano-pr-reviewer",
  ACCESS_TEAM_DOMAIN: TEAM_DOMAIN,
  ACCESS_AUD: AUDIENCE,
  OBSERVABILITY_TOKEN: "fixture-observability-token",
};

const keyPair = await crypto.subtle.generateKey(
  { ...SIGNATURE_ALGORITHM, modulusLength: 2048, publicExponent: new Uint8Array([1, 0, 1]) },
  true,
  ["sign", "verify"],
);
const publicJWK = { ...(await crypto.subtle.exportKey("jwk", keyPair.publicKey)), kid: KEY_ID };

function base64URL(bytes) {
  return btoa(String.fromCharCode(...bytes))
    .replaceAll("+", "-")
    .replaceAll("/", "_")
    .replaceAll("=", "");
}

function encodeSegment(value) {
  return base64URL(new TextEncoder().encode(JSON.stringify(value)));
}

async function accessJWT(claims) {
  const unsigned = `${encodeSegment({ alg: "RS256", kid: KEY_ID })}.${encodeSegment(claims)}`;
  const signature = await crypto.subtle.sign(
    SIGNATURE_ALGORITHM,
    keyPair.privateKey,
    new TextEncoder().encode(unsigned),
  );
  return `${unsigned}.${base64URL(new Uint8Array(signature))}`;
}

function validClaims() {
  return { iss: `https://${TEAM_DOMAIN}`, aud: [AUDIENCE], exp: NOW_MS / 1000 + 300 };
}

function fakeCloudflare() {
  const upstreamCalls = [];
  return {
    upstreamCalls,
    dependencies: {
      now: () => NOW_MS,
      fetch: async (input, init) => {
        if (input === `https://${TEAM_DOMAIN}/cdn-cgi/access/certs`) {
          return Response.json({ keys: [publicJWK] });
        }
        upstreamCalls.push({ url: input, init });
        return Response.json({ success: true, errors: [], result: { events: { events: [] } } });
      },
    },
  };
}

function queryRequest(jwt, path = queryPath(ACCOUNT)) {
  const headers = { "Content-Type": "application/json" };
  if (jwt !== undefined) {
    headers[ACCESS_JWT_HEADER] = jwt;
  }
  return new Request("https://logs.pr-agent.infra.goodkind.io" + path, {
    method: "POST",
    headers,
    body: JSON.stringify({
      queryId: "fixture",
      timeframe: { from: NOW_MS - 60_000, to: NOW_MS },
      parameters: { filters: [{ key: "delivery_id", operation: "eq", type: "string", value: "d1" }] },
      limit: 10,
      view: "events",
    }),
  });
}

test("a query with a valid Access identity is sent upstream with the script filter and secret token", async function () {
  const cloudflare = fakeCloudflare();

  const response = await handleLogQuery(
    queryRequest(await accessJWT(validClaims())),
    ENV,
    cloudflare.dependencies,
  );

  assert.equal(response.status, 200);
  assert.equal(cloudflare.upstreamCalls.length, 1);
  const call = cloudflare.upstreamCalls[0];
  assert.equal(call.url, CLOUDFLARE_API + queryPath(ACCOUNT));
  assert.equal(call.init.headers.Authorization, "Bearer fixture-observability-token");
  const forwarded = JSON.parse(call.init.body);
  assert.deepEqual(forwarded.parameters.filters.map((filter) => filter.key), [
    "delivery_id",
    "$metadata.service",
  ]);
  assert.equal(forwarded.parameters.filters[1].value, "agoodkind-nano-pr-reviewer");
});

test("a query without an Access identity is rejected before any upstream call", async function () {
  const cloudflare = fakeCloudflare();

  const response = await handleLogQuery(queryRequest(undefined), ENV, cloudflare.dependencies);

  assert.equal(response.status, 403);
  assert.equal(cloudflare.upstreamCalls.length, 0);
});

test("an Access identity for another application is rejected", async function () {
  const cloudflare = fakeCloudflare();
  const claims = { ...validClaims(), aud: ["another-application"] };

  const response = await handleLogQuery(
    queryRequest(await accessJWT(claims)),
    ENV,
    cloudflare.dependencies,
  );

  assert.equal(response.status, 403);
  assert.equal(cloudflare.upstreamCalls.length, 0);
});

test("an expired Access identity is rejected", async function () {
  const cloudflare = fakeCloudflare();
  const claims = { ...validClaims(), exp: NOW_MS / 1000 - 1 };

  const response = await handleLogQuery(
    queryRequest(await accessJWT(claims)),
    ENV,
    cloudflare.dependencies,
  );

  assert.equal(response.status, 403);
});

test("a request for any other Cloudflare API path returns 404", async function () {
  const cloudflare = fakeCloudflare();

  const response = await handleLogQuery(
    queryRequest(await accessJWT(validClaims()), `/accounts/${ACCOUNT}/tokens`),
    ENV,
    cloudflare.dependencies,
  );

  assert.equal(response.status, 404);
  assert.equal(cloudflare.upstreamCalls.length, 0);
});
