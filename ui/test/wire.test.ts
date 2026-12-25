// node --test test/ (from ui/): the generated live socket contract accepts the events each kind
// declares, with their body class, and refuses the rest.
import { test } from "node:test";
import assert from "node:assert/strict";
import "../ts/wire.gen.ts";

const ok = (kind: unknown, event: unknown, data: unknown) =>
  (globalThis as unknown as { stackrWire: { ok(k: unknown, e: unknown, d: unknown): boolean } }).stackrWire.ok(kind, event, data);

const sample = JSON.stringify({ cpu: [{ t: "2026-12-25T00:00:00Z", v: 1 }], mem: null });

test("html and trigger events of each kind", () => {
  assert.equal(ok("canvas", "graph", "<div></div>"), true);
  assert.equal(ok("canvas", "footer:abc", "<p>x</p>"), true);
  assert.equal(ok("flip", "tsheld", "changed"), true);
  assert.equal(ok("move", "placement", "changed"), true);
  assert.equal(ok("drawer", "end", "null"), true);
});

test("wrong name is refused", () => {
  assert.equal(ok("canvas", "points", "<p></p>"), false);
  assert.equal(ok("flip", "graph", "changed"), false);
  assert.equal(ok("canvas", "footer:", "<p></p>"), false);
  assert.equal(ok("nope", "graph", "<p></p>"), false);
});

test("missing or wrong typed fields are refused", () => {
  assert.equal(ok("canvas", "graph", undefined), false);
  assert.equal(ok(undefined, "graph", "x"), false);
  assert.equal(ok("constructor", "graph", "x"), false);
});

test("json body must parse and match its shape", () => {
  assert.equal(ok("metrics", "points", sample), true);
  assert.equal(ok("metrics", "points", JSON.stringify({ tile: {}, replicas: {} })), true);
  assert.equal(ok("metrics", "points", "<div></div>"), false);
  assert.equal(ok("metrics", "points", JSON.stringify({ cpu: [{ t: 1, v: 1 }] })), false);
  assert.equal(ok("metrics", "points", JSON.stringify({ cpu: [{ t: "x" }] })), false);
  assert.equal(ok("metrics", "points", JSON.stringify({ tile: [1], replicas: {} })), false);
});
