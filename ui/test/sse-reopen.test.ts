// node --test test/ (from ui/): main.js refreshes a stream's region once when the stream opens again after a drop.
import { test } from "node:test";
import assert from "node:assert/strict";

type Fn = (e: unknown) => void;
const handlers: Record<string, Fn[]> = {};
const g = globalThis as Record<string, unknown>;
const triggered: Array<[unknown, string]> = [];
const dispatched: string[] = [];
// the canvas: htmx.process re-reads its sse-connect the way the sse extension does
const graph = {
  id: "graph",
  attrs: { "sse-connect": "/acme/-/events?n=1" } as Record<string, string>,
  hasAttribute: (n: string) => n in graph.attrs,
  getAttribute: (n: string) => graph.attrs[n] ?? null,
  "htmx-internal-data": { initHash: "x" },
};
// the drawer's log pane as it is on the page now
const paneOf = (url: string) => ({
  marks: [] as string[],
  setAttribute(n: string) {
    this.marks.push(n);
  },
  querySelector: () => ({ getAttribute: () => url }),
});
let pane = paneOf("/logs?container=a");
const fetches: unknown[][] = [];
const opened: string[] = [];
const processed: unknown[] = [];
let settle: () => void = () => {};
let fail: () => void = () => {};
g.document = {
  addEventListener: (n: string, f: Fn) => (handlers[n] ??= []).push(f),
  dispatchEvent: (e: { type: string }) => dispatched.push(e.type),
  querySelector: (s: string) => (s === "side-drawer log-pane" ? pane : null),
  querySelectorAll: () => [],
  getElementById: (id: string) => (id === "graph" ? graph : null),
  body: {},
};
g.window = g;
g.CSS = { escape: (s: string) => s };
g.location = new URL("http://local/acme/shop/dev");
g.htmx = {
  trigger: (el: unknown, n: string) => triggered.push([el, n]),
  defineExtension: () => {},
  ajax: (...args: unknown[]) => {
    fetches.push(args);
    return new Promise<void>((ok, bad) => ((settle = ok), (fail = bad)));
  },
  process: (el: { attrs?: Record<string, string> }) => {
    processed.push(el);
    if (el.attrs?.["sse-connect"]) (g.htmx as { createEventSource: (u: string) => unknown }).createEventSource(el.attrs["sse-connect"]);
  },
  createEventSource: (u: string) => {
    opened.push(u);
    return { readyState: 1, close() {}, addEventListener() {} };
  },
};
// main.js runs a 15 s sweep: no timer, so node exits when the tests do
(globalThis as { setInterval?: unknown }).setInterval = () => 0;
await import("../static/js/main.js");

const fire = (name: string, target: unknown) => handlers[name].forEach((f) => f({ target }));
const refresher = { id: "", hasAttribute: (n: string) => n === "data-poll-retry", getAttribute: () => "sse:tsheld" };
const stream = (attrs: string[], id = "") => ({ id, hasAttribute: (n: string) => attrs.includes(n), querySelector: () => refresher });

test("the first open after a drop fires the refresh once; a first open or a second open does not", () => {
  const el = stream([]);
  fire("htmx:sseOpen", el);
  assert.equal(triggered.length, 0, "a first open is not a reconnect");
  fire("htmx:sseError", el);
  fire("htmx:sseOpen", el);
  assert.deepEqual(triggered, [[refresher, "sse:tsheld"]]);
  fire("htmx:sseOpen", el);
  assert.equal(triggered.length, 1, "no drop in between, no refresh (a morph re-processing the element opens again)");
});

test("the element's own data-poll-retry is the refresh, a job stream and a canvas are special", () => {
  triggered.length = 0;
  const own = { id: "", hasAttribute: (n: string) => n === "data-poll-retry", getAttribute: () => "sse:connectors", querySelector: () => null };
  fire("htmx:sseError", own);
  fire("htmx:sseOpen", own);
  assert.deepEqual(triggered, [[own, "sse:connectors"]]);

  triggered.length = 0;
  const job = stream(["sse-close"]);
  fire("htmx:sseError", job);
  fire("htmx:sseOpen", job);
  assert.equal(triggered.length, 0, "a job stream resumes by Last-Event-ID");

  const graph = stream([], "graph");
  fire("htmx:sseError", graph);
  fire("htmx:sseOpen", graph);
  assert.deepEqual(dispatched, ["graph-stale"]);
  assert.equal(triggered.length, 0);
});

const tick = () => new Promise((r) => setImmediate(r));

test("a settled graph fetch reopens the canvas stream once, and that open does not fetch again", async () => {
  fire("graph-stale", null);
  assert.equal(fetches.length, 1);
  assert.deepEqual(opened, [], "no new stream before the fetched page is in");
  settle();
  await tick();
  assert.deepEqual(opened, ["/acme/-/events?n=1"], "one new source for #graph");
  assert.deepEqual(processed, [graph]);
  assert.equal(graph["htmx-internal-data"].initHash, null, "htmx must not skip the element");
  fire("htmx:sseOpen", graph);
  assert.equal(fetches.length, 1, "the new stream's open does not ask for the page again");
});

test("a failed graph fetch leaves the canvas stream as it was", async () => {
  opened.length = 0;
  processed.length = 0;
  fire("graph-stale", null);
  fail();
  await tick();
  assert.deepEqual(opened, []);
  assert.deepEqual(processed, []);
});

test("a drawer redrawn after a drop marks its log as having a gap, when it is the same log", () => {
  const el = { id: "", hasAttribute: () => false, querySelector: (s: string) => (s.startsWith("log-pane") ? { getAttribute: () => "/logs?container=a" } : refresher) };
  const swap = () => handlers["htmx:afterSwap"].forEach((f) => f({ target: {}, detail: { requestConfig: { elt: refresher } } }));
  swap();
  assert.deepEqual(pane.marks, [], "a redraw without a drop");
  fire("htmx:sseError", el);
  fire("htmx:sseOpen", el);
  swap();
  assert.deepEqual(pane.marks, ["gap"]);
  fire("htmx:sseError", el);
  fire("htmx:sseOpen", el);
  pane = paneOf("/logs?container=b");
  swap();
  assert.deepEqual(pane.marks, [], "a new container starts a new log");
});
