// node --test test/ (from ui/): confirm-dialog enables its opener, rendered
// disabled, when the element upgrades, so an early click is never lost.
import { test } from "node:test";
import assert from "node:assert/strict";

const g = globalThis as Record<string, unknown>;
g.HTMLElement = class {};
let Ctor: new () => Record<string, unknown>;
g.customElements = { define: (_: string, c: typeof Ctor) => (Ctor = c) };
await import("../static/js/elements/confirm-dialog.js");

test("connecting enables the opener", () => {
  const opener = { disabled: true };
  const el = Object.assign(new Ctor(), {
    closest: () => null,
    addEventListener: () => {},
    hasAttribute: () => false,
    querySelectorAll: (sel: string) => (sel === "button[data-open]" ? [opener] : []),
  });
  (el.connectedCallback as () => void).call(el);
  assert.equal(opener.disabled, false);
});

test("include posts every match, ticks only when checked", () => {
  const box = (name: string, checked: boolean) => ({  name, value: "on", type: "checkbox", checked, disabled: false, hasAttribute: () => true });
  const wrapper = {};
  const el = Object.assign(new Ctor(), {
    parentElement: wrapper,
    getAttribute: (a: string) => (a === "include" ? "input[type=checkbox]" : null),
    querySelectorAll: () => [box("stop", true), box("backup", true), box("other", false)],
  });
  const sent: string[][] = [];
  const params = { append: (k: string, v: string) => sent.push([k, v]) };
  const fire = (target: unknown) => (el.onConfig as (e: unknown) => void)({ target, detail: { parameters: params } });
  fire({}); // not the wrapper's own request
  assert.deepEqual(sent, []);
  fire(wrapper);
  assert.deepEqual(sent, [["stop", "on"], ["backup", "on"]]);
});

test("Enter in an early step moves on and does not post", () => {
  let clicked = 0;
  const next = { click: () => clicked++ };
  const step = { hidden: false, querySelector: (s: string) => (s === "[data-next]" ? next : null) };
  const el = Object.assign(new Ctor(), { querySelectorAll: () => [{ hidden: true, querySelector: () => null }, step] });
  const e = { target: { closest: () => el }, defaultPrevented: false, stopped: false, preventDefault() { this.defaultPrevented = true; }, stopPropagation() { this.stopped = true; } };
  (el.onStepSubmit as (e: unknown) => void)(e);
  assert.equal(clicked, 1);
  assert.ok(e.defaultPrevented && e.stopped);
  // the last step has no Next: its submit goes through
  const last = { hidden: false, querySelector: () => null };
  const el2 = Object.assign(new Ctor(), { querySelectorAll: () => [last] });
  const e2 = { target: { closest: () => el2 }, defaultPrevented: false, preventDefault() { this.defaultPrevented = true; }, stopPropagation() {} };
  (el2.onStepSubmit as (e: unknown) => void)(e2);
  assert.equal(e2.defaultPrevented, false);
});

test("disconnect removes the config listener from the saved parent", () => {
  const calls: string[] = [];
  const wrapper = { addEventListener: (t: string) => calls.push("add " + t), removeEventListener: (t: string) => calls.push("remove " + t) };
  const el = Object.assign(new Ctor(), {
    parentElement: wrapper,
    closest: () => null,
    addEventListener: () => {},
    removeEventListener: () => {},
    hasAttribute: () => false,
    querySelectorAll: () => [],
  });
  (el.connectedCallback as () => void).call(el);
  el.parentElement = null; // gone by the time disconnectedCallback runs
  (el.disconnectedCallback as () => void).call(el);
  assert.deepEqual(calls, ["add htmx:configRequest", "remove htmx:configRequest"]);
});

// a form marked data-abort gets htmx:abort when the dialog is backed out of
function abortable(dialog: unknown) {
  const aborted: string[] = [];
  const form = { dispatchEvent: (e: { type: string }) => aborted.push(e.type), reset: () => aborted.push("reset") };
  const parts: Record<string, unknown> = { dialog, "form[data-abort]": form };
  const el = Object.assign(new Ctor(), { querySelector: (s: string) => parts[s] ?? null, querySelectorAll: () => [] });
  return { el, aborted };
}

test("Cancel aborts the request of a data-abort form and empties it", () => {
  const dialog = { close: () => {} };
  const { el, aborted } = abortable(dialog);
  const target = { closest: (s: string) => (s === "confirm-dialog" ? el : s === "[data-cancel]" ? {} : null) };
  (el.onClick as (e: unknown) => void)({ target });
  assert.deepEqual(aborted, ["htmx:abort", "reset"]);
});

test("Escape aborts the request of a data-abort form and empties it", () => {
  const { el, aborted } = abortable({ close: () => {} });
  (el.onEscape as () => void)();
  assert.deepEqual(aborted, ["htmx:abort", "reset"]);
});

test("a dialog with no data-abort form aborts nothing", () => {
  const el = Object.assign(new Ctor(), { querySelector: (s: string) => (s === "dialog" ? { close: () => {} } : null), querySelectorAll: () => [] });
  const target = { closest: (s: string) => (s === "confirm-dialog" ? el : s === "[data-cancel]" ? {} : null) };
  assert.doesNotThrow(() => (el.onClick as (e: unknown) => void)({ target }));
});

// the Nodes shell dialog has no data-abort form, but a Cancel still leaves no typed password behind
test("Cancel empties a typed password when no form aborts", () => {
  const pw = { value: "typed" };
  const el = Object.assign(new Ctor(), {
    querySelector: (s: string) => (s === "dialog" ? { close: () => {} } : null),
    querySelectorAll: () => [pw],
  });
  const target = { closest: (s: string) => (s === "confirm-dialog" ? el : s === "[data-cancel]" ? {} : null) };
  (el.onClick as (e: unknown) => void)({ target });
  assert.equal(pw.value, "");
});
