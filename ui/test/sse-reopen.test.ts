// node --test test/ (from ui/): main.js refreshes a stream's region once when the stream opens again after a drop.
import { test } from "node:test";
import assert from "node:assert/strict";

type Fn = (e: unknown) => void;
const handlers: Record<string, Fn[]> = {};
const g = globalThis as Record<string, unknown>;
const triggered: Array<[unknown, string]> = [];
const dispatched: string[] = [];
g.document = {
  addEventListener: (n: string, f: Fn) => (handlers[n] ??= []).push(f),
  dispatchEvent: (e: { type: string }) => dispatched.push(e.type),
  querySelector: () => null,
  querySelectorAll: () => [],
  getElementById: () => null,
  body: {},
};
g.window = g;
g.htmx = { trigger: (el: unknown, n: string) => triggered.push([el, n]), defineExtension: () => {} };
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
