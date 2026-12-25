import test from "node:test";
import assert from "node:assert/strict";

// A minimal page: the element registers its listeners on document.
const on: Record<string, (e: unknown) => void> = {};
Object.assign(globalThis, {
  window: { setTimeout: () => 0, clearTimeout: () => {} },
  document: { visibilityState: "visible", getElementById: () => null, addEventListener: (n: string, f: (e: unknown) => void) => (on[n] = f), removeEventListener: () => {} },
  HTMLElement: class {
    textContent = "";
    attrs: Record<string, string> = {};
    addEventListener(): void {}
    setAttribute(k: string, v: string): void { this.attrs[k] = v; }
    getAttribute(k: string): string | null { return this.attrs[k] ?? null; }
    removeAttribute(k: string): void { delete this.attrs[k]; }
  },
});
let Toast: new () => { textContent: string; connectedCallback(): void };
Object.assign(globalThis, { customElements: { define: (_: string, c: typeof Toast) => (Toast = c) } });
await import("../static/js/elements/flash-toast.js");

const poll = (target: string) => ({ closest: () => ({ getAttribute: () => "every 3s" }), getAttribute: () => target });
const fail = (status: number, target = "#drawer"): void =>
  on["htmx:responseError"]({ detail: { elt: poll(target), xhr: { status, statusText: "" } } });

test("a refused poll says access ended, a restart does not", () => {
  const t = new Toast();
  t.connectedCallback();
  fail(502, "#banners");
  fail(404); // a drawer of something deleted
  assert.equal(t.textContent, "");
  fail(404, "#banners");
  assert.equal(t.textContent, "Access ended. Reload the page.");
  for (const s of [401, 403]) {
    t.textContent = "";
    fail(s);
    assert.equal(t.textContent, "Access ended. Reload the page.");
  }
});

test("a background poll whose block was swapped out still clears Reconnecting", () => {
  const t = new Toast();
  t.connectedCallback();
  let attached = true; // the poller, swapped out by its own answer
  const elt = { closest: () => (attached ? { getAttribute: () => "every 3s" } : null), getAttribute: () => null };
  on["htmx:configRequest"]({ detail: { elt } });
  attached = false;
  const real = Date.now;
  try {
    on["htmx:responseError"]({ detail: { elt, xhr: { status: 502, statusText: "" } } }); // starts the clock
    assert.equal(t.textContent, "");
    Date.now = () => real() + 11_000;
    on["htmx:responseError"]({ detail: { elt, xhr: { status: 502, statusText: "" } } });
    assert.equal(t.textContent, "Reconnecting\u2026");
  } finally {
    Date.now = real;
  }
  // htmx tells a parent still on the page, and keeps the poller in requestConfig
  const parent = { closest: () => null, getAttribute: () => null };
  on["htmx:afterRequest"]({ detail: { elt: parent, requestConfig: { elt }, successful: true } });
  assert.ok("leaving" in t.attrs, "the warning fades out once a poll works");
});
