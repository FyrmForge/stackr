// node --test test/ (from ui/): the live address regions' guard in main.js.
// Closing a form resets it (so Cancel leaves nothing dirty); a plain details
// never holds a stream update, an open form does.
import { test } from "node:test";
import assert from "node:assert/strict";

type Fn = (e: unknown) => void;
const handlers: Record<string, Fn[]> = {};
const g = globalThis as Record<string, unknown>;
g.document = {
  addEventListener: (n: string, f: Fn) => (handlers[n] ??= []).push(f),
  querySelector: () => null,
  querySelectorAll: () => [],
  getElementById: () => null,
  body: {},
};
g.window = g;
g.setInterval = () => 1; // the wait for a free viewer is not run here
const fetched: string[] = [];
g.clearInterval = () => {};
let morphExt: { handleSwap: (style: string, target: unknown, fragment: unknown) => unknown } | undefined;
let morphOpts: { callbacks: { beforeAttributeUpdated: (a: string, n: unknown, m: string) => boolean } } | undefined;
g.htmx = { trigger: () => {}, defineExtension: (n: string, e: typeof morphExt) => { if (n === "morph") morphExt = e; }, ajax: (_m: string, url: string) => fetched.push(url), process: () => {} };
g.Idiomorph = { morph: (_t: unknown, _f: unknown, o: typeof morphOpts) => { morphOpts = o; return []; } };
// main.js runs a 15 s sweep: no timer, so node exits when the tests do
(globalThis as { setInterval?: unknown }).setInterval = () => 0;
await import("../static/js/main.js");

test("closing a form resets it and lets its fields catch up", () => {
  let reset = 0;
  const events: string[] = [];
  const field = { dispatchEvent: (e: { type: string }) => events.push(e.type) };
  const form = { reset: () => reset++, querySelectorAll: () => [field] };
  const details = (open: boolean, form1 = true) => ({
    open,
    matches: (s: string) => form1 && s === "details[data-form]",
    querySelectorAll: () => [form],
  });
  const fire = (d: unknown) => handlers["toggle"].forEach((h) => h({ target: d }));
  fire(details(true));
  assert.equal(reset, 0, "opening resets nothing");
  fire(details(false, false));
  assert.equal(reset, 0, "a plain details is not a form");
  fire(details(false));
  assert.equal(reset, 1);
  assert.deepEqual(events, ["change"]);
});

test("only an open form holds a stream update, a plain details does not", () => {
  const asked: string[] = [];
  const el = (open: string | null) => ({
    hasAttribute: () => true,
    querySelector: (s: string) => {
      asked.push(s);
      // what the page has open: a form, or only a plain details
      return open && s.split(",").includes(open) ? {} : null;
    },
    querySelectorAll: () => [],
    getAttribute: () => "/x",
    id: "r",
    isConnected: true,
  });
  const fire = (e: unknown) => {
    let prevented = 0;
    handlers["htmx:sseBeforeMessage"].forEach((h) => h({ target: e, preventDefault: () => prevented++ }));
    return prevented;
  };
  assert.equal(fire(el("details[data-form][open]")), 1, "an open form holds");
  assert.equal(fire(el("details[open]")), 0, "a plain open details does not");
  assert.ok(asked.every((s) => !s.split(",").includes("details[open]")), asked.join("|"));
});

test("a details stays open through a morph only inside a stream region", () => {
  const swap = (guarded: boolean) => {
    morphExt!.handleSwap("morph:innerHTML", { closest: (s: string) => (guarded && s === "[data-sse-guard]" ? {} : null), querySelectorAll: () => [] }, { children: [] });
    return morphOpts!.callbacks.beforeAttributeUpdated("open", { tagName: "DETAILS", hasAttribute: () => false }, "remove");
  };
  assert.equal(swap(true), false, "inside a region the open details is kept");
  assert.equal(swap(false), true, "elsewhere the server's answer closes it, as after a save");
});

test("a stream that opens again fetches its region, the first open does not", () => {
  const region = (guard: boolean) => ({
    hasAttribute: (a: string) => guard && a === "data-sse-guard",
    querySelector: () => null,
    querySelectorAll: () => [],
    getAttribute: () => "/x",
    id: "r",
    isConnected: true,
    classList: { toggle: () => {}, add: () => {}, remove: () => {} },
    closest: () => null,
  });
  const open = (el: unknown) => handlers["htmx:sseOpen"].forEach((h) => h({ target: el, detail: {} }));
  fetched.length = 0;
  const el = region(true);
  open(el);
  assert.deepEqual(fetched, [], "the page has just been drawn");
  open(el);
  assert.deepEqual(fetched, ["/x"]);
  const other = region(false);
  open(other);
  open(other);
  assert.deepEqual(fetched, ["/x"], "another stream is left alone");
});
