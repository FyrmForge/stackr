// node --test test/ (from ui/): save-bar counts a refused form as changed, puts
// back other forms' edits after a non-save request redraws the drawer, and
// opens a closed accordion row before its invalid field reports.
import { test } from "node:test";
import assert from "node:assert/strict";

const g = globalThis as Record<string, any>;
g.HTMLElement = class {};
g.HTMLInputElement = class {};
g.HTMLSelectElement = class {};
g.HTMLTextAreaElement = class {};
g.HTMLFormElement = class {};
g.Event = class {};
const handlers: Record<string, (e: unknown) => void> = {};
g.document = { addEventListener: (n: string, f: (e: unknown) => void) => (handlers[n] = f), getElementById: () => null, removeEventListener: () => {} };
let Ctor: new () => Record<string, any>;
g.customElements = { define: (_: string, c: typeof Ctor) => (Ctor = c) };
await import("../static/js/elements/save-bar.js");

const input = (value: string, def: string, attrs: Record<string, boolean> = {}) => {
  const c: any = Object.assign(new g.HTMLInputElement(), {
    type: "text", value, defaultValue: def, name: "n", labels: [], valid: true, form: null as unknown,
    getAttribute: () => null,
    closest: () => null,
    dispatchEvent: () => {},
    checkValidity() { return this.valid; },
    reportValidity() { this.reported = true; return false; },
  });
  c.attrs = attrs;
  return c;
};
const form = (id: string, cs: any[], refused = false) => {
  const f: any = Object.assign(new g.HTMLFormElement(), {
    id, elements: cs, isConnected: true,
    hasAttribute: (a: string) => (a === "data-refused" ? refused : false),
    removeAttribute: () => {}, querySelectorAll: () => [], requestSubmit() { this.submitted = true; },
    closest: () => null,
  });
  cs.forEach((c) => (c.form = f));
  return f;
};
const bar = (forms: any[]) => {
  const list = { textContent: "" };
  const drawer: any = { addEventListener: () => {}, contains: () => true, querySelectorAll: () => forms };
  const el: any = Object.assign(new Ctor(), {
    parentElement: drawer, addEventListener: () => {},
    querySelector: () => list, hidden: true,
  });
  el.connectedCallback();
  return el;
};

test("an unchanged refused form keeps the bar and is posted by Save", () => {
  const f = form("f", [input("typed", "typed")], true);
  const el = bar([f]);
  el.paint();
  assert.equal(el.hidden, false);
  el.save();
  assert.equal(f.submitted, true);
  const plain = bar([form("p", [input("a", "a")])]);
  plain.paint();
  assert.equal(plain.hidden, true);
});

test("another form's typed edit is back after a request elsewhere redraws", () => {
  const a = input("typed", "stored");
  const fa = form("a", [a]);
  const fb = form("b", [input("x", "x")]);
  const el = bar([fa, fb]);
  const xhr = {};
  handlers["htmx:beforeRequest"]({ detail: { elt: { closest: () => fb }, xhr } });
  a.value = "stored"; // the redraw
  handlers["htmx:afterSettle"]({ detail: { xhr } });
  assert.equal(a.value, "typed");
});

test("an invalid field in a closed row opens its details first", () => {
  const bad = input("", "x");
  bad.valid = false;
  const row = { open: false, parentElement: null };
  bad.closest = (s: string) => (s === "details" ? row : null);
  const el = bar([form("f", [bad])]);
  el.save();
  assert.equal(row.open, true);
  assert.equal(bad.reported, true);
});
