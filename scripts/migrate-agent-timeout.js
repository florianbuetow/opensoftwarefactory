// One-time migration: adds "timeout_seconds": 600 to every stored agent.json that lacks it,
// removes step-level "timeout" from "agent" steps in stored workflow.json files, and updates the
// size in each object's metadata. Safe to run twice.
// Usage: node scripts/migrate-agent-timeout.js [blobstore data directory]
import { readFile, writeFile, rename, readdir } from "node:fs/promises";
import path from "node:path";
import { fileURLToPath } from "node:url";

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const data = process.argv[2] || path.join(root, "services/blobstore/data");
const objects = path.join(data, "objects"), metadata = path.join(data, "meta");
const DEFAULT_TIMEOUT_SECONDS = 600;

async function walk(dir, targetName) {
  const files = [];
  let items;
  try { items = await readdir(dir, { withFileTypes: true }); } catch (e) { if (e.code === "ENOENT") return files; throw e; }
  for (const item of items) {
    const full = path.join(dir, item.name);
    if (item.isDirectory()) files.push(...await walk(full, targetName));
    else if (item.isFile() && item.name === targetName) files.push(full);
  }
  return files.sort();
}

async function optional(file) { try { return await readFile(file, "utf8"); } catch (e) { if (e.code === "ENOENT") return null; throw e; } }

function withTimeoutSeconds(text, definition) {
  const end = text.lastIndexOf("}");
  const body = text.slice(0, end).trimEnd(), tail = text.slice(end + 1);
  const indent = (text.match(/\n([ \t]+)"/) || [])[1];
  const member = indent === undefined ? `"timeout_seconds":${DEFAULT_TIMEOUT_SECONDS}` : `\n${indent}"timeout_seconds": ${DEFAULT_TIMEOUT_SECONDS}\n`;
  const next = body + (body.endsWith("{") ? "" : ",") + member + "}" + tail;
  const want = JSON.stringify({ ...definition, timeout_seconds: DEFAULT_TIMEOUT_SECONDS });
  try { if (JSON.stringify(JSON.parse(next)) === want) return next; } catch { /* fall through */ }
  return JSON.stringify({ ...definition, timeout_seconds: DEFAULT_TIMEOUT_SECONDS }, null, 2) + "\n";
}

async function replace(file, text) {
  const temp = `${file}.migration-${process.pid}`;
  await writeFile(temp, text);
  await rename(temp, file);
}

async function planMetadata(id, size, changes, metaInfo) {
  const metaFile = path.join(metadata, id + ".json"), metaText = await optional(metaFile);
  let meta = null;
  if (metaText !== null) {
    try { meta = JSON.parse(metaText); } catch (e) { throw new Error(`Metadata of ${id} is not valid JSON: ${e.message}`); }
    if (meta.id !== id) throw new Error(`Metadata ID mismatch: ${id}`);
  }
  const fixSize = meta !== null && meta.size !== size;
  return { metaFile, metaText, meta, fixSize, ...metaInfo, id, size, changes };
}

const changes = [];
let unchanged = 0;

for (const file of await walk(path.join(objects, "agents"), "agent.json")) {
  const id = path.relative(objects, file).split(path.sep).join("/");
  const text = await readFile(file, "utf8");
  let definition;
  try { definition = JSON.parse(text); } catch (e) { throw new Error(`${id} is not valid JSON: ${e.message}`); }
  if (definition === null || typeof definition !== "object" || Array.isArray(definition)) throw new Error(`${id} is not a JSON object`);
  const has = Object.hasOwn(definition, "timeout_seconds");
  const next = has ? text : withTimeoutSeconds(text, definition);
  const size = Buffer.byteLength(next);
  const entry = await planMetadata(id, size, !has ? [`added "timeout_seconds": ${DEFAULT_TIMEOUT_SECONDS}`] : [], { file, next, changed: !has });
  if (!entry.changed && !entry.fixSize) { unchanged++; continue; }
  changes.push(entry);
}

for (const file of await walk(path.join(objects, "workflows"), "workflow.json")) {
  const id = path.relative(objects, file).split(path.sep).join("/");
  const text = await readFile(file, "utf8");
  let definition;
  try { definition = JSON.parse(text); } catch (e) { throw new Error(`${id} is not valid JSON: ${e.message}`); }
  if (definition === null || typeof definition !== "object" || Array.isArray(definition)) throw new Error(`${id} is not a JSON object`);
  let removed = 0;
  for (const step of definition.steps || []) {
    if (step && step.service === "agent" && Object.hasOwn(step, "timeout")) {
      delete step.timeout;
      removed++;
    }
  }
  const next = removed ? JSON.stringify(definition, null, 2) + (text.endsWith("\n") ? "\n" : "") : text;
  const size = Buffer.byteLength(next);
  const entry = await planMetadata(id, size, removed ? [`removed step timeout on ${removed} agent step(s)`] : [], { file, next, changed: removed > 0 });
  if (!entry.changed && !entry.fixSize) { unchanged++; continue; }
  changes.push(entry);
}

for (const c of changes) {
  if (c.changed) await replace(c.file, c.next);
  if (c.fixSize) await replace(c.metaFile, JSON.stringify({ ...c.meta, size: c.size }) + (c.metaText.endsWith("\n") ? "\n" : ""));
  const parts = [...c.changes];
  if (c.fixSize) parts.push(`metadata size ${c.meta.size} -> ${c.size}`);
  if (c.meta === null) parts.push("no metadata file");
  console.log(`${c.id}: ${parts.join(", ")}`);
}
console.log(`${changes.filter(c => c.changed).length} files changed, ${changes.filter(c => c.fixSize).length} metadata sizes corrected, ${unchanged} already up to date`);
