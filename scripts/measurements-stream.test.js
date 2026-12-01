import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { createMeasurementsStream } from "./create-measurements-stream.js";

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const settings = { base: "http://observe.test", user: "u", password: "p", definition: '{"fields":[]}' };

// Answers the schema lookup and the creation with the given statuses and records every call.
function openObserve(schemaStatus, createStatus = 200) {
  const calls = [];
  const request = async (url, options = {}) => {
    calls.push({ url, method: options.method || "GET", body: options.body, authorization: options.headers.Authorization });
    const status = (options.method || "GET") === "GET" ? schemaStatus : createStatus;
    return { status, ok: status >= 200 && status < 300 };
  };
  return { calls, request };
}

test("a missing stream is created from the column list", async () => {
  const { calls, request } = openObserve(404);
  assert.equal(await createMeasurementsStream({ ...settings, request }), true);
  assert.deepEqual(calls.map((call) => `${call.method} ${call.url}`), [
    "GET http://observe.test/api/default/streams/factory_measurements/schema?type=logs",
    "POST http://observe.test/api/default/streams/factory_measurements?type=logs",
  ]);
  assert.equal(calls[1].body, settings.definition);
  assert.equal(calls[1].authorization, "Basic " + Buffer.from("u:p").toString("base64"));
});

test("an existing stream is left alone", async () => {
  const { calls, request } = openObserve(200);
  assert.equal(await createMeasurementsStream({ ...settings, request }), false);
  assert.equal(calls.length, 1);
});

test("any other answer fails", async () => {
  await assert.rejects(createMeasurementsStream({ ...settings, request: openObserve(500).request }), /HTTP 500/);
  await assert.rejects(createMeasurementsStream({ ...settings, request: openObserve(404, 400).request }), /HTTP 400 when creating/);
});

test("the column list names the columns the metric series read", async () => {
  const definition = JSON.parse(await readFile(path.join(root, "services/openobserve/factory-measurements-stream.json"), "utf8"));
  const columns = new Set(definition.fields.map((field) => field.name));
  for (const column of ["kind", "status", "trace_id", "execution_id", "workflow", "agent", "model", "duration_ms", "input_tokens", "output_tokens", "metric_name", "number_value", "target_trace_id", "cost_status", "converted_amount", "display_currency"])
    assert.ok(columns.has(column), `column ${column} is missing`);
});
