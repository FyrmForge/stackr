// node --test test/ (from ui/): show-when reads a radio group as well as a select.
import { test } from "node:test";
import assert from "node:assert/strict";

const g = globalThis as Record<string, any>;
g.HTMLElement = class {};
g.customElements = { define: () => {} };
const { controlValue } = await import("../static/js/elements/show-when.js");

const form = (items: Record<string, unknown>) => ({ elements: { namedItem: (n: string) => items[n] ?? null } }) as unknown as HTMLFormElement;

test("a radio group is its picked value", () => {
  assert.equal(controlValue(form({ mode: { value: "headscale" } }), "mode"), "headscale");
});
test("a group with none picked, a select and a missing control", () => {
  assert.equal(controlValue(form({ mode: { value: "" } }), "mode"), "");
  assert.equal(controlValue(form({ region: { value: "eu" } }), "region"), "eu");
  assert.equal(controlValue(form({}), "mode"), "");
  assert.equal(controlValue(null, "mode"), "");
});
