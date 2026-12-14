import { mkdirSync } from "node:fs";
import path from "node:path";

export function isolatedWranglerEnv(baseDirectory, extra = {}) {
  const env = {};
  for (const [key, value] of Object.entries(process.env)) {
    if (key.startsWith("CLOUDFLARE_") || key.startsWith("WRANGLER_")) {
      continue;
    }
    env[key] = value;
  }
  const homeDirectory = path.join(baseDirectory, "wrangler-home");
  const configDirectory = path.join(baseDirectory, "wrangler-config");
  const logDirectory = path.join(baseDirectory, "wrangler-logs");
  mkdirSync(homeDirectory, { recursive: true });
  mkdirSync(configDirectory, { recursive: true });
  mkdirSync(logDirectory, { recursive: true });
  return {
    ...env,
    HOME: homeDirectory,
    XDG_CONFIG_HOME: configDirectory,
    WRANGLER_SEND_METRICS: "false",
    WRANGLER_LOG_PATH: logDirectory,
    ...extra,
  };
}
