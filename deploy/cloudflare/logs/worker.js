import { readBoundedText } from "../worker/servicelogs.js";

export const CLOUDFLARE_API = "https://api.cloudflare.com/client/v4";
export const ACCESS_JWT_HEADER = "Cf-Access-Jwt-Assertion";
export const MAXIMUM_QUERY_BYTES = 64 * 1024;

const CERTS_PATH = "/cdn-cgi/access/certs";
const SIGNATURE_ALGORITHM = { name: "RSASSA-PKCS1-v1_5", hash: "SHA-256" };

export function queryPath(account) {
  return `/accounts/${account}/workers/observability/telemetry/query`;
}

function failure(status, code, message) {
  return Response.json(
    { success: false, errors: [{ code, message }], messages: [], result: null },
    { status },
  );
}

function base64URLBytes(segment) {
  const padded = segment.replaceAll("-", "+").replaceAll("_", "/").padEnd(
    Math.ceil(segment.length / 4) * 4,
    "=",
  );
  return Uint8Array.from(atob(padded), (character) => character.charCodeAt(0));
}

function decodeSegment(segment) {
  return JSON.parse(new TextDecoder().decode(base64URLBytes(segment)));
}

export async function verifyAccessJWT(token, env, dependencies) {
  const parts = token.split(".");
  if (parts.length !== 3) {
    return false;
  }

  let header;
  let claims;
  try {
    header = decodeSegment(parts[0]);
    claims = decodeSegment(parts[1]);
  } catch {
    return false;
  }

  if (header.alg !== "RS256") {
    return false;
  }

  const issuer = `https://${env.ACCESS_TEAM_DOMAIN}`;
  const certs = await dependencies.fetch(issuer + CERTS_PATH);
  if (!certs.ok) {
    return false;
  }

  const { keys } = await certs.json();
  const jwk = Array.isArray(keys) ? keys.find((key) => key.kid === header.kid) : undefined;
  if (jwk === undefined) {
    return false;
  }

  const key = await crypto.subtle.importKey("jwk", jwk, SIGNATURE_ALGORITHM, false, ["verify"]);
  const signed = new TextEncoder().encode(`${parts[0]}.${parts[1]}`);
  if (!(await crypto.subtle.verify(SIGNATURE_ALGORITHM, key, base64URLBytes(parts[2]), signed))) {
    return false;
  }

  const audiences = Array.isArray(claims.aud) ? claims.aud : [claims.aud];
  return claims.iss === issuer &&
    audiences.includes(env.ACCESS_AUD) &&
    typeof claims.exp === "number" &&
    claims.exp * 1000 > dependencies.now();
}

export function scopeQuery(query, script) {
  const parameters = query.parameters ?? {};
  const filters = Array.isArray(parameters.filters) ? parameters.filters : [];
  return {
    ...query,
    parameters: {
      ...parameters,
      filterCombination: "and",
      filters: [
        ...filters,
        { key: "$metadata.service", operation: "includes", type: "string", value: script },
      ],
    },
  };
}

export async function handleLogQuery(request, env, dependencies) {
  const url = new URL(request.url);
  if (request.method !== "POST" || url.pathname !== queryPath(env.ACCOUNT_ID)) {
    return failure(404, 404, "not found");
  }

  if (!env.ACCESS_TEAM_DOMAIN || !env.ACCESS_AUD || !env.OBSERVABILITY_TOKEN || !env.SCRIPT) {
    return failure(500, 500, "log proxy is not configured");
  }

  const token = request.headers.get(ACCESS_JWT_HEADER) ?? "";
  if (!(await verifyAccessJWT(token, env, dependencies))) {
    return failure(403, 403, "Cloudflare Access identity is missing or invalid");
  }

  const body = await readBoundedText(request, MAXIMUM_QUERY_BYTES);
  if (body === null) {
    return failure(413, 413, "query too large");
  }

  let query;
  try {
    query = JSON.parse(body);
  } catch {
    return failure(400, 400, "query must be JSON");
  }

  const combination = query?.parameters?.filterCombination;
  if (combination !== undefined && combination !== "and") {
    return failure(400, 400, "only the and filter combination is supported");
  }

  const upstream = await dependencies.fetch(CLOUDFLARE_API + url.pathname, {
    method: "POST",
    headers: {
      Authorization: `Bearer ${env.OBSERVABILITY_TOKEN}`,
      "Content-Type": "application/json",
    },
    body: JSON.stringify(scopeQuery(query, env.SCRIPT)),
  });

  return new Response(upstream.body, {
    status: upstream.status,
    headers: { "Content-Type": "application/json" },
  });
}

export default {
  fetch(request, env) {
    return handleLogQuery(request, env, {
      fetch: (input, init) => fetch(input, init),
      now: () => Date.now(),
    });
  },
};
