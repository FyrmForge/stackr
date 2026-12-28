// node --test test/ (from ui/): main.js restores the open release rows after
// an SSE swap, which sets no detail.target.
import { test } from "node:test";
import assert from "node:assert/strict";

type Fn = (e: unknown) => void;
const handlers: Record<string, Fn[]> = {};
const g = globalThis as Record<string, unknown>;
const noop = (): void => {};
g.document = {
  addEventListener: (n: string, f: Fn) => (handlers[n] ??= []).push(f),
  querySelector: () => null,
  querySelectorAll: () => [],
  getElementById: () => null,
  body: {},
};
g.window = g;
g.htmx = { trigger: noop, defineExtension: noop };
// main.js runs a 15 s sweep: no timer, so node exits when the tests do
(globalThis as { setInterval?: unknown }).setInterval = () => 0;
await import("../static/js/main.js");

test("open release rows reopen after an SSE swap", () => {
  const row = { open: false };
  const body: Record<string, unknown> = {
    id: "rel-body",
    querySelectorAll: () => [{ dataset: { id: "r1" } }],
    querySelector: (sel: string) => (sel === 'details[data-id="r1"]' ? row : null),
  };
  body.closest = (sel: string) => (sel === "#rel-body" ? body : null);
  handlers["htmx:sseBeforeMessage"].forEach((f) => f({ target: body }));
  handlers["htmx:afterSwap"].forEach((f) => f({ target: body, detail: {} }));
  assert.equal(row.open, true);
});

test("Clear filters empties the preserved search box", () => {
  const box = { value: "stale" };
  g.document = Object.assign(g.document as object, { getElementById: (id: string) => (id === "rel-q" ? box : null) });
  const link = { closest: (sel: string) => (sel === "[data-rel-clear]" ? link : null) };
  for (const f of handlers["click"] ?? []) {
    try { f({ target: link, preventDefault: noop }); } catch { /* other click handlers need a real DOM */ }
  }
  assert.equal(box.value, "");
});

test("a stale graph is refetched inside #graph without the drawer", () => {
  let call: unknown[] = [];
  g.htmx = { trigger: noop, ajax: (...a: unknown[]) => ((call = a), Promise.resolve()) };
  g.location = { href: "http://x.test/acme/shop?drawer=env%3A1&tab=releases" };
  handlers["graph-stale"].forEach((f) => f({}));
  assert.deepEqual(call, ["GET", "/acme/shop?tab=releases", { target: "#graph", select: "#graph > *", swap: "innerHTML" }]);
});
