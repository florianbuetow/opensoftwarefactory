import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { findViolations } from "./code-docs.js";

function repo(files) {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), "code-docs-"));
  for (const [name, content] of Object.entries(files)) {
    fs.mkdirSync(path.dirname(path.join(root, name)), { recursive: true });
    fs.writeFileSync(path.join(root, name), content);
  }
  execFileSync("git", ["init", "-q"], { cwd: root });
  execFileSync("git", ["add", "-f", "."], { cwd: root });
  return root;
}

test("reports links to ignored files and to tracked files inside ignored folders", () => {
  const root = repo({
    ".gitignore": "secret.md\nprivate/\n",
    "README.md": [
      "[ok](docs/guide.md) [anchor](#top) [web](https://example.com/private/x.md)",
      "[bad](secret.md) ![img](private/sub/pic.png \"title\")",
      "[ref]: ./private/notes.md",
      "`[code](secret.md)`",
      "```",
      "[fenced](secret.md)",
      "```",
    ].join("\n"),
    "docs/guide.md": "[up](../secret.md#part) [abs](/private/tracked.md)",
    "private/tracked.md": "tracked although ignored",
    "notes.md": "[outside](../../elsewhere.md)",
  });
  const lines = findViolations(root).map(({ file, target }) => `${file} references gitignored ${target}`);
  assert.deepEqual(lines.sort(), [
    "README.md references gitignored private/notes.md",
    "README.md references gitignored private/sub/pic.png",
    "README.md references gitignored secret.md",
    "docs/guide.md references gitignored private/tracked.md",
    "docs/guide.md references gitignored secret.md",
  ]);
});

test("passes when no link reaches an ignored path", () => {
  const root = repo({ ".gitignore": "plans/\n", "README.md": "[guide](GUIDE.md)", "GUIDE.md": "" });
  assert.deepEqual(findViolations(root), []);
});
