// node --test test/ (from ui/): main.js closes the stream of an element that left the page (a closed
// drawer, a morph's removed node, a remount's old clone). The sweep runs after a settle and when a drawer closes.
import { test } from "node:test";
import assert from "node:assert/strict";

type Fn = (e: unknown) => void;
type Src = { readyState: number; closed: boolean; close(): void; addEventListener(): void };
type El = { isConnected: boolean; attrs: Record<string, string>; "htmx-internal-data": { sseEventSource?: Src; initHash?: null } | undefined; hasAttribute(n: string): boolean; getAttribute(n: string): string | null; setAttribute(n: string, v: string): void; removeAttribute(n: string): void };
const handlers: Record<string, Fn[]> = {};
const g = globalThis as Record<string, unknown>;
g.document = {
  addEventListener: (n: string, f: Fn) => (handlers[n] ??= []).push(f),
  dispatchEvent: () => true,
  querySelector: () => null,
  querySelectorAll: () => [],
  getElementById: () => null,
  body: {},
};
g.window = g;
g.CSS = { escape: (s: string) => s };
g.location = new URL("http://local/acme/shop/dev");
g.htmx = {
  trigger() {},
  defineExtension() {},
  ajax: () => new Promise(() => {}),
  process() {},
};
// main.js sweeps every 15 s: the stub keeps the test process from waiting on it
const ticks: Array<() => void> = [];
g.setInterval = (f: () => void) => {
  ticks.push(f);
  return 0;
};
await import("../static/js/main.js");

const fire = (name: string, detail: unknown) => handlers[name]?.forEach((f) => f(detail));

// an EventSource stand-in: close() moves it to CLOSED like the real one
function source(): Src {
  const s: Src = {
    readyState: 1,
    closed: false,
    close() {
      s.closed = true;
      s.readyState = 2;
    },
    addEventListener() {},
  };
  return s;
}

// a stream region: its element carries the stream the sse extension opened on it
function region(src: Src, connected = true): El {
  const attrs: Record<string, string> = { "sse-connect": "/acme/-/drawer/events" };
  return {
    isConnected: connected,
    attrs,
    "htmx-internal-data": { sseEventSource: src },
    hasAttribute: (n: string) => n in attrs,
    getAttribute: (n: string) => attrs[n] ?? null,
    setAttribute: (n: string, v: string) => void (attrs[n] = v),
    removeAttribute: (n: string) => void delete attrs[n],
  };
}

test("a quiet stream (no event ever) is closed when its drawer closes", () => {
  const src = source();
  const el = region(src);
  fire("htmx:afterProcessNode", { target: el });
  fire("drawer-closed", { target: el });
  assert.equal(src.closed, false, "the element is still on the page");
  el.isConnected = false; // the drawer body was emptied
  fire("drawer-closed", { target: el });
  assert.deepEqual([src.closed, src.readyState], [true, 2]);
});

test("a morph that removes a live region closes its stream at the settle", () => {
  const gone = source();
  const kept = source();
  const a = region(gone);
  const b = region(kept);
  fire("htmx:afterProcessNode", { target: a });
  fire("htmx:afterProcessNode", { target: b });
  a.isConnected = false;
  fire("htmx:afterSettle", { target: b });
  assert.deepEqual([gone.closed, kept.closed], [true, false]);
});

test("a remount's clone gets its own stream and the old element's stream goes", () => {
  const old = source();
  const fresh = source();
  const el = region(old);
  fire("htmx:afterProcessNode", { target: el });
  el.isConnected = false; // e.replaceWith(clone)
  const clone = region(fresh);
  fire("htmx:afterProcessNode", { target: clone });
  fire("htmx:afterSettle", { target: clone });
  assert.deepEqual([old.closed, fresh.closed], [true, false]);
});

test("a native EventSource is closed the same way", () => {
  const native = { readyState: 1, closed: false, close() { this.closed = true; this.readyState = 2; }, addEventListener() {} };
  const el = region(native as unknown as Src);
  fire("htmx:afterProcessNode", { target: el });
  el.isConnected = false;
  fire("htmx:afterSettle", { target: el });
  assert.equal(native.closed, true);
});

test("an element removed with no event is swept by the interval", () => {
  const src = source();
  const el = region(src);
  fire("htmx:afterProcessNode", { target: el });
  el.isConnected = false; // a bare remove(): no event follows
  ticks.forEach((f) => f());
  assert.equal(src.closed, true);
});

test("a drawer closed before its stream opened leaves none behind", () => {
  const src = source();
  src.readyState = 0;
  const el = region(src);
  fire("htmx:afterProcessNode", { target: el });
  el.isConnected = false;
  fire("drawer-closed", { target: el });
  assert.equal(src.closed, true);
});
