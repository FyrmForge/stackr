// node --test test/ (from ui/): fill-from shows the typed value only while it passes the pattern.
import { test } from "node:test";
import assert from "node:assert/strict";

const g = globalThis as Record<string, any>;
g.HTMLElement = class {};
g.customElements = { define: () => {} };
const { pick } = await import("../static/js/elements/fill-from.js");

const tag = "^tag:[a-z][a-z0-9-]{0,62}$";
test("a good value is shown, trimmed and lower cased", () => {
  assert.equal(pick(" Tag:Web ", tag, true, "tag:stackr"), "tag:web");
});
test("an empty or refused value shows the fallback", () => {
  assert.equal(pick("", tag, true, "tag:stackr"), "tag:stackr");
  assert.equal(pick("stackr", tag, true, "tag:stackr"), "tag:stackr");
  assert.equal(pick("tag:", tag, true, "tag:stackr"), "tag:stackr");
  assert.equal(pick("x", "[", false, "fb"), "fb");
});
test("with no pattern any value shows", () => {
  assert.equal(pick("abc", null, false, "fb"), "abc");
});
