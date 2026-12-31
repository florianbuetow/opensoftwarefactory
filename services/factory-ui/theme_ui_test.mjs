import assert from "node:assert/strict";
import fs from "node:fs";
import test from "node:test";
import vm from "node:vm";

const app = fs.readFileSync(new URL("web/app.js", import.meta.url), "utf8");
const html = fs.readFileSync(new URL("web/index.html", import.meta.url), "utf8");
const css = fs.readFileSync(new URL("web/style.css", import.meta.url), "utf8");

test("index.html and style.css wire the top-bar theme toggle and data-theme overrides", () => {
  assert.match(html, /id="theme-toggle"/);
  assert.match(html, /localStorage\.getItem\("factory\.theme"\)/);
  assert.match(css, /:root\[data-theme="dark"\]/);
  assert.match(css, /:root:not\(\[data-theme="light"\]\)/);
  assert.match(css, /\.theme-toggle\s*\{/);
});

test("theme toggle cycles System, Light, and Dark with immediate visual change on first click", () => {
  const snippet = app.slice(app.indexOf("function getThemeMode()"), app.indexOf("// icon returns"));
  const store = new Map();
  let systemDark = false;
  let clickHandler = null;
  const btn = {
    title: "",
    attrs: {},
    children: [],
    setAttribute(k, v) { this.attrs[k] = v; },
    replaceChildren(...c) { this.children = c; },
    addEventListener(ev, fn) { if (ev === "click") clickHandler = fn; },
  };
  const ctx = {
    THEME_KEY: "factory.theme",
    localStorage: {
      getItem: (k) => (store.has(k) ? store.get(k) : null),
      setItem: (k, v) => store.set(k, v),
      removeItem: (k) => store.delete(k),
    },
    document: { documentElement: { dataset: {} } },
    window: { matchMedia: () => ({ matches: systemDark, addEventListener() {} }) },
    $: (id) => (id === "theme-toggle" ? btn : null),
    icon: (name) => ({ icon: name }),
    h: (tag, _props, text) => ({ tag, text }),
  };
  vm.createContext(ctx);
  vm.runInContext(`${snippet}\nglobalThis.api = { getThemeMode, isDarkTheme, nextThemeMode, applyThemeMode, setupThemeToggle };`, ctx);

  ctx.api.setupThemeToggle();
  assert.equal(ctx.api.getThemeMode(), "system");
  assert.equal(ctx.api.isDarkTheme(), false);
  assert.equal(ctx.document.documentElement.dataset.theme, undefined);

  // When OS is light, first click jumps straight to dark, then light, then back to system.
  clickHandler();
  assert.equal(ctx.api.getThemeMode(), "dark");
  assert.equal(ctx.api.isDarkTheme(), true);
  assert.equal(ctx.document.documentElement.dataset.theme, "dark");
  assert.equal(store.get("factory.theme"), "dark");

  clickHandler();
  assert.equal(ctx.api.getThemeMode(), "light");
  assert.equal(ctx.api.isDarkTheme(), false);
  assert.equal(ctx.document.documentElement.dataset.theme, "light");

  clickHandler();
  assert.equal(ctx.api.getThemeMode(), "system");
  assert.equal(ctx.document.documentElement.dataset.theme, undefined);
  assert.equal(store.has("factory.theme"), false);

  // When OS is dark, first click jumps straight to light.
  systemDark = true;
  assert.equal(ctx.api.isDarkTheme(), true);
  clickHandler();
  assert.equal(ctx.api.getThemeMode(), "light");
  assert.equal(ctx.api.isDarkTheme(), false);
});
