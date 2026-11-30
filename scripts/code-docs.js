#!/usr/bin/env node
// Report tracked Markdown files that link to git-ignored paths, including
// tracked files inside ignored folders. Exits 1 when any violation is found.
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

// Link targets from inline links and images, and from reference definitions.
const INLINE_LINK = /!?\[[^\]]*\]\(\s*<?([^)\s>]+)>?(?:\s+["'(][^)]*)?\)/g;
const REFERENCE_DEFINITION = /^\s{0,3}\[[^\]]+\]:\s*<?(\S+?)>?(?:\s+.*)?$/gm;

export function linkTargets(markdown) {
  const prose = markdown
    .replace(/^(\s*)(```|~~~)[\s\S]*?^\1\2.*$/gm, "")
    .replace(/`[^`\n]*`/g, "");
  const targets = [];
  for (const pattern of [INLINE_LINK, REFERENCE_DEFINITION]) {
    for (const match of prose.matchAll(pattern)) targets.push(match[1]);
  }
  return targets;
}

// Resolve a link target to a repository-relative path, or null when it is not a local file.
export function resolveTarget(root, file, target) {
  if (/^[a-z][a-z0-9+.-]*:/i.test(target) || target.startsWith("#") || target.startsWith("//")) return null;
  let local = target.split(/[?#]/)[0];
  if (!local) return null;
  try {
    local = decodeURIComponent(local);
  } catch {
    // Keep the raw target when it is not valid percent-encoding.
  }
  const absolute = local.startsWith("/")
    ? path.join(root, local)
    : path.resolve(root, path.dirname(file), local);
  const relative = path.relative(root, absolute);
  if (!relative || relative.startsWith("..") || path.isAbsolute(relative)) return null;
  return relative.split(path.sep).join("/");
}

// Return the subset of paths that .gitignore rules match, ignoring whether they are tracked.
function ignoredPaths(root, paths) {
  if (paths.length === 0) return new Set();
  let output = "";
  try {
    output = execFileSync("git", ["check-ignore", "--no-index", "--stdin", "-z"], {
      cwd: root,
      input: paths.join("\0"),
      encoding: "utf8",
    });
  } catch (error) {
    if (error.status !== 1) throw error;
  }
  return new Set(output.split("\0").filter(Boolean));
}

function markdownFiles(root) {
  return execFileSync("git", ["ls-files", "-z", "--", "*.md"], { cwd: root, encoding: "utf8" })
    .split("\0")
    .filter((file) => file && fs.existsSync(path.join(root, file)));
}

export function findViolations(root, files = markdownFiles(root)) {
  const references = [];
  for (const file of files) {
    const markdown = fs.readFileSync(path.join(root, file), "utf8");
    for (const target of linkTargets(markdown)) {
      const resolved = resolveTarget(root, file, target);
      if (resolved) references.push({ file, target: resolved });
    }
  }
  const ignored = ignoredPaths(root, [...new Set(references.map((reference) => reference.target))]);
  const seen = new Set();
  return references.filter((reference) => {
    const key = `${reference.file}\0${reference.target}`;
    if (!ignored.has(reference.target) || seen.has(key)) return false;
    seen.add(key);
    return true;
  });
}

function main() {
  const root = execFileSync("git", ["rev-parse", "--show-toplevel"], { encoding: "utf8" }).trim();
  const files = markdownFiles(root);
  process.stdout.write(`Scanning ${files.length} Markdown files for references to git-ignored paths...\n`);
  const violations = findViolations(root, files);
  for (const { file, target } of violations) {
    process.stderr.write(`${file} references gitignored ${target}\n`);
  }
  if (violations.length > 0) {
    process.stderr.write(`Found ${violations.length} reference(s) to git-ignored paths.\n`);
    process.exit(1);
  }
  process.stdout.write("No references to git-ignored paths found.\n");
}

if (process.argv[1] === fileURLToPath(import.meta.url)) main();
