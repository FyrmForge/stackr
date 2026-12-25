// node --test test/ (from ui/): the log pane on a small fake DOM. A reset empties the rows and keeps
// the reader's filter, follow and state; a batch of rows lands in full, is filtered and trimmed.
import { test } from "node:test";
import assert from "node:assert/strict";

type Rec = { addedNodes: El[]; removedNodes: El[] };

class MO {
  cb: (rs: Rec[]) => void;
  pending: Rec[] = [];
  constructor(cb: (rs: Rec[]) => void) {
    this.cb = cb;
  }
  observe(t: El) {
    t.observers.push(this);
  }
  disconnect() {}
  queue(r: Rec) {
    if (this.pending.length === 0) {
      queueMicrotask(() => {
        const rs = this.pending;
        this.pending = [];
        this.cb(rs);
      });
    }
    this.pending.push(r);
  }
}

// the parts of a DOM element the pane reads and writes
class El extends EventTarget {
  attrs = new Map<string, string>();
  children: El[] = [];
  parent: El | null = null;
  observers: MO[] = [];
  dataset: Record<string, string> = {};
  hidden = false;
  scrollTop = 0;
  value = "";
  textContent = "";
  constructor(attrs: Record<string, string> = {}) {
    super();
    for (const [k, v] of Object.entries(attrs)) this.attrs.set(k, v);
  }
  get scrollHeight() {
    return this.children.length * 10;
  }
  get childNodes() {
    return this.children;
  }
  get childElementCount() {
    return this.children.length;
  }
  get firstElementChild() {
    return this.children[0] ?? null;
  }
  getAttribute(n: string) {
    return this.attrs.get(n) ?? null;
  }
  setAttribute(n: string, v: string) {
    this.attrs.set(n, v);
  }
  toggleAttribute(n: string, on: boolean) {
    if (on) this.attrs.set(n, "");
    else this.attrs.delete(n);
  }
  querySelector(sel: string): El | null {
    const m = /^\[([\w-]+)(?:="([^"]*)")?\]$/.exec(sel);
    if (!m) throw new Error("selector not in the fake: " + sel);
    const walk = (e: El): El | null => {
      for (const c of e.children) {
        if (c.attrs.has(m[1]) && (m[2] === undefined || c.attrs.get(m[1]) === m[2])) return c;
        const hit = walk(c);
        if (hit) return hit;
      }
      return null;
    };
    return walk(this);
  }
  append(...kids: El[]) {
    for (const k of kids) {
      this.children.push(k);
      k.parent = this;
      for (const o of this.observers) o.queue({ addedNodes: [k], removedNodes: [] });
    }
  }
  replaceChildren() {
    const old = this.children;
    this.children = [];
    for (const k of old) k.parent = null;
    this.scrollTop = 0; // an emptied box sits at the top
    for (const o of this.observers) o.queue({ addedNodes: [], removedNodes: old });
  }
  remove() {
    const p = this.parent;
    if (!p) return;
    p.children = p.children.filter((c) => c !== this);
    this.parent = null;
    for (const o of p.observers) o.queue({ addedNodes: [], removedNodes: [this] });
  }
  dispatchEvent(e: Event) {
    const r = super.dispatchEvent(e);
    if (e.bubbles && this.parent) this.parent.dispatchEvent(e);
    return r;
  }
}

const defined = new Map<string, new () => El>();
Object.assign(globalThis, {
  HTMLElement: El,
  customElements: { define: (n: string, c: new () => El) => void defined.set(n, c) },
  MutationObserver: MO,
  addEventListener() {},
});
await import("../ts/log-pane.ts");
const Pane = defined.get("log-pane")!;

const tick = () => new Promise((r) => setImmediate(r));
const row = (level: string, text: string) => {
  const r = new El({ "data-level": level });
  r.dataset.level = level;
  r.textContent = text;
  return r;
};

// a pane as the template draws it: filters, the lines box, the state word
function pane(level = "") {
  const p = new Pane();
  p.setAttribute("level", level);
  const min = new El({ "data-level": "" });
  const lines = new El({ "data-lines": "" });
  p.append(min, new El({ "data-search": "" }), new El({ "data-toggle": "follow" }), lines);
  p.connectedCallback();
  return { p, lines, min };
}

test("a reset empties the rows and keeps the filter, follow and state", async () => {
  const { p, lines, min } = pane("warn");
  p.dispatchEvent(new Event("htmx:sseOpen"));
  lines.append(row("info", "a"), row("error", "b"));
  await tick();
  assert.deepEqual(lines.children.map((c) => c.hidden), [true, false]);

  p.dispatchEvent(new CustomEvent("sse:reset"));
  lines.dispatchEvent(new Event("scroll")); // the browser reports the emptied pane at the top
  assert.equal(lines.children.length, 0);
  assert.equal(min.value, "warn");
  assert.equal(p.getAttribute("state"), "open");

  lines.append(row("warn", "c"), row("info", "d"));
  await tick();
  assert.deepEqual(lines.children.map((c) => c.hidden), [false, true], "the filter still applies");
  assert.equal(lines.scrollTop, lines.scrollHeight, "follow still holds the tail");
});

test("a batch of 1000 rows lands in full, is filtered row by row, and the newest 3000 stay", async () => {
  const { lines } = pane("error");
  for (let i = 0; i < 999; i++) lines.append(row("info", "r" + i));
  lines.append(row("error", "last"));
  await tick();
  assert.equal(lines.children.length, 1000);
  assert.equal(lines.children.filter((c) => !c.hidden).length, 1);

  for (let i = 0; i < 2500; i++) lines.append(row("error", "x" + i));
  await tick();
  assert.equal(lines.children.length, 3000);
  assert.equal(lines.children[0].textContent, "r500", "the oldest 500 went");
  assert.equal(lines.children.at(-1)?.textContent, "x2499");
});
