// node --test test/ (from ui/): the sse extension keeps one stream per element. htmx deletes an element's
// internal data when its attributes change (a morph that moves ?was=), so the extension must find the old
// stream on the element itself; else every state change leaves one more stream open.
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import vm from "node:vm";

type Src = { url: string; closed: boolean; onerror: unknown; onopen: unknown; readyState: number; addEventListener: () => void; close: () => void };
const sources: Src[] = [];
let ext: { init(api: unknown): void; onEvent(name: string, e: unknown): void } | undefined;
const store = new WeakMap<object, Record<string, unknown>>();
const api = {
  getInternalData: (el: object) => {
    if (!store.has(el)) store.set(el, {});
    return store.get(el)!;
  },
  getAttributeValue: (el: { attrs: Record<string, string> }, n: string) => el.attrs[n] ?? null,
  triggerEvent: () => true,
  triggerErrorEvent: () => {},
  bodyContains: () => true,
  getClosestMatch: () => null,
  getTriggerSpecs: () => [],
};
const sandbox = {
  htmx: {
    defineExtension: (_: string, e: typeof ext) => (ext = e),
    createEventSource: (url: string): Src => {
      const s: Src = { url, closed: false, onerror: null, onopen: null, readyState: 1, addEventListener() {}, close() { this.closed = true; this.readyState = 2; } };
      sources.push(s);
      return s;
    },
  },
  EventSource: { CLOSED: 2 },
  window: { setTimeout: (f: () => void) => { timers.push(f); return 0; } },
};
const timers: Array<() => void> = [];
vm.runInNewContext(readFileSync(new URL("../static/js/vendor/sse.min.js", import.meta.url), "utf8"), sandbox);
ext!.init(api);
const open = () => sources.filter((s) => !s.closed).map((s) => s.url);
const el = { attrs: { "sse-connect": "/live?was=1" } as Record<string, string>, querySelectorAll: () => [] };
const process = () => ext!.onEvent("htmx:afterProcessNode", { target: el });
// what htmx does when an attribute of a processed element changes: forget everything it keeps on it
const deInit = () => store.delete(el);

test("processing the element again after htmx wiped its data closes the stream it had", () => {
  process();
  assert.deepEqual(open(), ["/live?was=1"]);
  for (const n of [2, 3, 4]) {
    deInit();
    el.attrs["sse-connect"] = `/live?was=${n}`;
    process();
  }
  assert.deepEqual(open(), ["/live?was=4"], "one stream, the newest");
});

test("a retry timer set by a replaced stream does nothing", () => {
  const before = sources.length;
  const old = sources[sources.length - 1];
  old.readyState = 2;
  (old.onerror as ((e: unknown) => void) | null)?.({});
  assert.equal(timers.length, 1, "the live stream schedules its retry");
  deInit();
  el.attrs["sse-connect"] = "/live?was=5";
  process();
  timers.pop()!();
  assert.equal(sources.length, before + 1, "only the replacement was created, not a retry of the old one");
  assert.deepEqual(open(), ["/live?was=5"]);
});
