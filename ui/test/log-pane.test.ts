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

// the parts of a DOM element the pane reads and writes; scrollHeight counts the
// rows that show, and reads counts layout reads so a test can count them
class El extends EventTarget {
  static reads = 0;
  static removes = 0;
  attrs = new Map<string, string>();
  children: El[] = [];
  parent: El | null = null;
  observers: MO[] = [];
  dataset: Record<string, string> = {};
  style: Record<string, string> = {};
  hidden = false;
  className = "";
  checked = false;
  scrollTop = 0;
  value = "";
  textContent = "";
  constructor(attrs: Record<string, string> = {}) {
    super();
    for (const [k, v] of Object.entries(attrs)) this.attrs.set(k, v);
  }
  get scrollHeight() {
    El.reads++;
    return this.children.filter((c) => !c.hidden).length * 10;
  }
  get clientHeight() {
    return 0;
  }
  get parentNode() {
    return this.parent;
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
  hasAttribute(n: string) {
    return this.attrs.has(n);
  }
  removeAttribute(n: string) {
    this.attrs.delete(n);
  }
  matches(sel: string) {
    return sel.split(", ").some((s) => this.attrs.has(s.slice(1, -1)));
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
    El.removes++;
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

// a Range over siblings: deleteContents drops the run in one pass
let ranges = 0;
class FakeRange {
  a: El | null = null;
  b: El | null = null;
  setStartBefore(n: El) {
    this.a = n;
  }
  setEndAfter(n: El) {
    this.b = n;
  }
  deleteContents() {
    ranges++;
    const p = this.a!.parent!;
    const i = p.children.indexOf(this.a!), j = p.children.indexOf(this.b!);
    const gone = p.children.splice(i, j - i + 1);
    for (const g of gone) g.parent = null;
    for (const o of p.observers) o.queue({ addedNodes: [], removedNodes: gone });
  }
}

const frames: Array<() => void> = [];
const defined = new Map<string, new () => El>();
Object.assign(globalThis, {
  HTMLElement: El,
  customElements: { define: (n: string, c: new () => El) => void defined.set(n, c) },
  MutationObserver: MO,
  addEventListener() {},
  document: { createRange: () => new FakeRange(), createElement: () => new El() },
  requestAnimationFrame: (f: () => void) => frames.push(f),
});
await import("../ts/log-pane.ts");
const Pane = defined.get("log-pane")!;

const tick = () => new Promise((r) => setImmediate(r));
// the browser's next frame: queued scroll work runs, then the scroll event of any clamp
const frame = () => frames.splice(0).forEach((f) => f());
const row = (level: string, text: string) => {
  const r = new El({ "data-level": level });
  r.dataset.level = level;
  r.textContent = text;
  return r;
};
// a change on a control inside the pane, as the browser bubbles it
const change = (p: El, el: El, type = "change") => {
  const e = new Event(type, { bubbles: true });
  Object.defineProperty(e, "target", { value: el });
  p.dispatchEvent(e);
};
// the browser clamps scrollTop to the new height and reports the scroll
const clamp = (lines: El) => {
  lines.scrollTop = Math.min(lines.scrollTop, lines.scrollHeight - lines.clientHeight);
  lines.dispatchEvent(new Event("scroll"));
};

// a pane as the template draws it: filters, the lines box, the state word
function pane(level = "") {
  const p = new Pane();
  p.setAttribute("level", level);
  const min = new El({ "data-level": "" });
  const search = new El({ "data-search": "" });
  const follow = new El({ "data-toggle": "follow" });
  follow.dataset.toggle = "follow";
  follow.checked = true;
  const lines = new El({ "data-lines": "" });
  p.append(min, search, follow, lines);
  p.connectedCallback();
  return { p, lines, min, search, follow };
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
  frame();
  assert.deepEqual(lines.children.map((c) => c.hidden), [false, true], "the filter still applies");
  assert.equal(lines.scrollTop, lines.scrollHeight, "follow still holds the tail");
});

test("a pane drawn again after a lost connection says that lines may be missing, once", async () => {
  const { p, lines } = pane();
  p.setAttribute("gap", ""); // main.js: the same log, a new pane
  p.dispatchEvent(new CustomEvent("sse:reset"));
  lines.append(row("info", "a"));
  await tick();
  assert.deepEqual(lines.children.map((c) => c.textContent), ["Some lines may be missing here.", "a"]);
  p.dispatchEvent(new CustomEvent("sse:reset"));
  assert.equal(lines.children.length, 0, "a later reset is no gap");
});

test("gap rows stay visible under a level and a search", async () => {
  const { p, lines, min, search } = pane();
  min.value = "error";
  search.value = "nothing matches";
  p.setAttribute("gap", "");
  p.dispatchEvent(new CustomEvent("sse:reset"));
  lines.append(row("info", "a"));
  await tick();
  assert.deepEqual(lines.children.map((c) => c.hidden), [false, true], "the gap note shows, the line does not");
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

test("a batch of rows reads the filter inputs once and lays out once", async () => {
  const { p, lines } = pane("info");
  let queries = 0;
  const query = p.querySelector.bind(p);
  p.querySelector = (s: string) => (s !== "[data-lines]" && queries++, query(s));
  frame(); // scroll work left by an earlier test
  El.reads = 0;
  for (let i = 0; i < 1000; i++) lines.append(row("error", "r" + i));
  await tick();
  frame();
  assert.equal(queries, 2, `the filter inputs were read ${queries} times for one batch`);
  assert.equal(El.reads, 1, "one layout read for the batch and its scroll");
});

test("a batch that trims the top drops the rows in one pass", async () => {
  const { lines } = pane();
  for (let i = 0; i < 3000; i++) lines.append(row("info", "r" + i));
  await tick();
  ranges = 0;
  El.removes = 0;
  lines.append(row("info", "one more"));
  await tick();
  assert.equal(lines.children.length, 3000);
  assert.equal(ranges, 1, "one range delete");
  assert.equal(El.removes, 0, "no row-by-row remove");
});

test("a reader scrolled up keeps its rows in place when the top is trimmed", async () => {
  const { p, lines, follow } = pane();
  for (let i = 0; i < 3000; i++) lines.append(row("info", "r" + i));
  await tick();
  frame();
  follow.checked = false;
  change(p, follow, "change");
  lines.scrollTop = 500; // the reader is 50 rows up
  lines.append(row("info", "new 1"), row("info", "new 2"));
  await tick();
  assert.equal(lines.scrollTop, 500 - 20, "the 20px of the 2 rows removed above come off scrollTop");
  assert.equal(lines.style.overflowAnchor, "none", "the browser does not correct the same shift");
});

test("a level pick or a search that shrinks the list keeps follow on", async () => {
  const { p, lines, min, follow } = pane();
  lines.append(...Array.from({ length: 20 }, (_, i) => row(i % 2 ? "error" : "info", "r" + i)));
  await tick();
  frame();
  min.value = "error";
  change(p, min, "change");
  clamp(lines); // the browser shortens the box to the shown rows and reports it
  assert.equal(follow.checked, true, "a shrink is not a scroll up");

  lines.append(row("error", "tail"));
  await tick();
  frame();
  assert.equal(lines.scrollTop, lines.scrollHeight, "follow still holds the tail");
});

test("rows landing between our scroll and its event keep follow on; the reader's scroll up stops it", async () => {
  const { lines, follow } = pane();
  lines.append(...Array.from({ length: 50 }, (_, i) => row("info", "r" + i)));
  await tick();
  frame(); // our own scroll to the tail; its event comes later
  lines.append(...Array.from({ length: 30 }, (_, i) => row("info", "s" + i)));
  lines.dispatchEvent(new Event("scroll"));
  assert.equal(follow.checked, true);
  lines.scrollTop -= 100;
  lines.dispatchEvent(new Event("scroll"));
  assert.equal(follow.checked, false);
});

test("ticking follow again after a scroll up holds, whatever scrolls before the jump to the tail", async () => {
  const { p, lines, follow } = pane();
  lines.append(...Array.from({ length: 100 }, (_, i) => row("info", "r" + i)));
  await tick();
  frame();
  lines.scrollTop = 200;
  lines.dispatchEvent(new Event("scroll"));
  assert.equal(follow.checked, false);
  follow.checked = true;
  change(p, follow, "change");
  lines.scrollTop = 190; // a trim moved it
  lines.dispatchEvent(new Event("scroll"));
  assert.equal(follow.checked, true);
});
