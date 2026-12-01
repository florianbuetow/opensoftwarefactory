// Creates the empty factory_measurements stream in OpenObserve from its column list when it is
// missing. OpenObserve otherwise creates a stream and its columns only as records arrive, and
// rejects a query that names a stream or column it has not seen yet.
import { readFile } from "node:fs/promises";
import path from "node:path";
import { fileURLToPath } from "node:url";

const stream = "factory_measurements";

// Resolves true when it created the stream and false when the stream already existed.
export async function createMeasurementsStream({ base, user, password, definition, request = fetch }) {
  const headers = { Authorization: "Basic " + Buffer.from(`${user}:${password}`).toString("base64"), "Content-Type": "application/json" };
  const url = `${base}/api/default/streams/${stream}`;
  const existing = await request(`${url}/schema?type=logs`, { headers });
  if (existing.status === 200) return false;
  if (existing.status !== 404) throw new Error(`OpenObserve answered HTTP ${existing.status} for the ${stream} stream`);
  const created = await request(`${url}?type=logs`, { method: "POST", headers, body: definition });
  if (!created.ok) throw new Error(`OpenObserve answered HTTP ${created.status} when creating the ${stream} stream`);
  return true;
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
  const lines = (await readFile(path.join(root, "services/openobserve/config/openobserve.env"), "utf8")).split(/\r?\n/);
  const config = Object.fromEntries(lines.filter((line) => line.includes("=") && !line.startsWith("#")).map((line) => [line.slice(0, line.indexOf("=")), line.slice(line.indexOf("=") + 1)]));
  if (!config.ZO_ROOT_USER_EMAIL || !config.ZO_ROOT_USER_PASSWORD) throw new Error("services/openobserve/config/openobserve.env holds no credentials");
  const definition = await readFile(path.join(root, "services/openobserve/factory-measurements-stream.json"), "utf8");
  const created = await createMeasurementsStream({ base: "http://localhost:5080", user: config.ZO_ROOT_USER_EMAIL, password: config.ZO_ROOT_USER_PASSWORD, definition });
  console.log(created ? `Created the empty ${stream} stream.` : `The ${stream} stream exists.`);
}
