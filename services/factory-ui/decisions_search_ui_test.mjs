import { test } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";

const read = (name) => fs.readFileSync(new URL(`web/${name}`, import.meta.url), "utf8");

test("Decisions has a search at the left of All/Waiting/Decided that narrows the table", () => {
  const decisions = read("decisions.js"), style = read("style.css");
  assert.match(decisions, /showBox\.replaceChildren\(search, h\("div", \{ className: "segmented"/, "the search comes first, at the left");
  assert.match(decisions, /\[c\.question, c\.workflow, titleCase\(c\.workflow\), c\.step, c\.rec\?\.decided_by, c\.trace\]/);
  assert.match(decisions, /&& matches\(c\) && !isHidden\(c\)/);
  assert.match(decisions, /state\.search \? "No decision matches" : "No decisions yet"/);
  assert.match(decisions, /ev\.key !== "Escape" \|\| !search\.value/);
  assert.match(style, /\.decisions-panel \.dec-search \{ flex: 0 1 200px;/);
});
