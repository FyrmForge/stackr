// node --test test/ (from ui/): the out of date bar's Reload is a click listener in main.js
// (the CSP forbids inline handlers) and reloads the page.
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import vm from "node:vm";

test("Reload on the out of date bar calls location.reload", () => {
  const listeners: Record<string, Array<(e: unknown) => void>> = {};
  let reloads = 0;
  const add = (n: string, f: (e: unknown) => void) => (listeners[n] ||= []).push(f);
  const sandbox = {
    document: { addEventListener: add, querySelectorAll: () => [], querySelector: () => null, getElementById: () => null, body: {} },
    window: { addEventListener: add },
    location: { reload: () => { reloads++; } },
    htmx: { defineExtension: () => {} },
    setInterval: () => 0, // main.js sweeps every 15 s
  };
  vm.runInNewContext(readFileSync(new URL("../static/js/main.js", import.meta.url), "utf8"), sandbox);

  const onReload = { target: { closest: (sel: string) => (sel === "[data-reload]" ? {} : null) } };
  for (const f of listeners.click ?? []) f(onReload);
  assert.equal(reloads, 1);

  const elsewhere = { target: { closest: () => null } };
  for (const f of listeners.click ?? []) f(elsewhere);
  assert.equal(reloads, 1);
});
