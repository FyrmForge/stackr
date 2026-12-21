// node --test test/ (from ui/): a row is held when it differs from what the
// server stored, not from the control's default (a refused save redraws the
// form with the refused values as defaults).
import { test } from "node:test";
import assert from "node:assert/strict";

const g = globalThis as Record<string, unknown>;
g.HTMLElement = class {};
class Sel {}
g.HTMLSelectElement = Sel;
class Inp {}
g.HTMLInputElement = Inp;
g.HTMLTextAreaElement = class {};
let Read: new () => Record<string, any>;
g.customElements = { define: (_: string, c: typeof Read) => (Read = c) };
await import("../ts/settings-read.ts");

const text = (o: Record<string, unknown>) => ({ value: "", defaultValue: "", dataset: {}, ...o });

test("a refused edit, redrawn as the default, still differs from what is stored", () => {
  const r = new Read();
  const c = text({ value: "8", defaultValue: "8", dataset: { stored: "4" } });
  assert.equal(r.dirty(c), true);
  r.reset(c);
  assert.equal(c.value, "4");
  assert.equal(r.dirty(c), false);
});

test("without a stored value the default is it", () => {
  const r = new Read();
  assert.equal(r.dirty(text({ value: "x", defaultValue: "x" })), false);
  assert.equal(r.dirty(text({ value: "y", defaultValue: "x" })), true);
});

test("a select compares its value with the stored one, option 0 when none matches", () => {
  const r = new Read();
  const opts = [{ value: "" }, { value: "true" }, { value: "false" }];
  const sel = (value: string, stored: string) => Object.assign(new Sel(), { value, options: opts, dataset: { stored } });
  assert.equal(r.dirty(sel("true", "")), true);
  assert.equal(r.dirty(sel("true", "true")), false);
  assert.equal(r.dirty(sel("", "gone")), false);
});

test("a group of radios is held by the checked one against the one checked when sent", () => {
  const r = new Read();
  const all: Record<string, any>[] = [];
  const radio = (value: string, checked: boolean) => {
    const o = Object.assign(new Inp(), {
      type: "radio", value, checked, defaultChecked: checked, dataset: { label: "node " + value },
      closest: () => ({ querySelectorAll: () => all }),
    });
    all.push(o);
    return o;
  };
  const a = radio("a", true);
  const b = radio("b", false);
  assert.equal(r.dirty(a), false);
  a.checked = false;
  b.checked = true;
  assert.equal(r.dirty(b), true);
  assert.equal(r.said(b), "node b");
  r.reset(b);
  assert.equal(a.checked, true);
  assert.equal(b.checked, false);
});

test("a row held without a pending footer shows its undo, and refresh has nothing to list", () => {
  g.document = { createElement: () => ({ className: "", textContent: "", append() {} }) };
  const r = new Read();
  const c = text({ value: "8", defaultValue: "4", dataset: { stored: "4" } });
  const undo = { hidden: true };
  const val = { childNodes: [], replaceChildren() {}, append() {} };
  const parts: Record<string, unknown> = { "[data-val]": val, "[data-undo]": undo, "[data-editor]": { querySelector: () => c } };
  const row = { querySelector: (s: string) => parts[s] ?? null };
  r.paint(row);
  assert.equal(undo.hidden, false);
  c.value = "4";
  r.paint(row);
  assert.equal(undo.hidden, true);
  r.querySelector = () => null;
  r.refresh();
});

test("a held value reads with the unit of the row at rest", () => {
  const r = new Read();
  assert.equal(r.said(text({ value: "96", dataset: { unit: " MB" } })), "96 MB");
  assert.equal(r.said(text({ value: "0.5", dataset: { unit: "" } })), "0.5");
  assert.equal(r.said(text({ value: "7" })), "7");
});

test("a change made while a button is pressed is held until the press ends, once", async () => {
  const r = new Read();
  const row = {};
  const done: unknown[] = [];
  r.commit = (x: unknown) => done.push(x);
  const e = { target: { closest: (s: string) => (s === "[data-row]" ? row : s === "[data-editor]" ? {} : null) } };
  const heard: Record<string, () => void> = {};
  let sig: AbortSignal | undefined;
  let pressed: object | null = {};
  let asked = "";
  g.document = {
    querySelector: (s: string) => ((asked = s), pressed),
    addEventListener: (t: string, f: () => void, o: { signal: AbortSignal }) => ((heard[t] = f), (sig = o.signal)),
  };
  r.onChange(e);
  assert.equal(asked, "button:active", "only a pressed button holds the commit, not a select or a checkbox");
  assert.equal(done.length, 0);
  heard.pointerup();
  assert.equal(sig!.aborted, true, "the other listener is dropped");
  assert.equal(done.length, 0, "not before the click that follows the release");
  await new Promise((res) => setTimeout(res, 5));
  assert.deepEqual(done, [row]);
  pressed = null;
  r.onChange(e);
  assert.equal(done.length, 2, "with no button pressed a change commits at once");
});
