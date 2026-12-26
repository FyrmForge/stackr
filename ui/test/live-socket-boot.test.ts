// node --test test/ (from ui/): the browser bootstrap of live-socket.ts, with a stubbed page.
import { test } from "node:test";
import assert from "node:assert/strict";

test("the health check has a 10 s deadline, and a check that hits it counts as no", async (t) => {
  const g = globalThis as Record<string, any>;
  const deadline = new AbortController();
  const timeout = t.mock.method(AbortSignal, "timeout", () => deadline.signal);
  // answers only when the deadline aborts it
  g.fetch = (_: string, o: { signal?: AbortSignal }) =>
    new Promise((_ok, fail) => o.signal?.addEventListener("abort", () => fail(new Error("timeout"))));
  const sockets: any[] = [];
  g.WebSocket = class {
    constructor() {
      sockets.push(this);
    }
    close() {}
    send() {}
  };
  const timers: Array<() => void> = [];
  t.mock.method(g, "setTimeout", (f: () => void) => timers.push(f));
  const htmx: { createEventSource?: (u: string) => unknown } = {};
  g.htmx = htmx;
  g.document = { addEventListener() {}, getElementById: () => null, querySelector: () => null, body: { hasAttribute: () => true } };
  g.window = { addEventListener() {} };
  g.location = { protocol: "https:", host: "stackr.test", pathname: "/acme" };
  g.localStorage = { getItem: () => null, setItem() {} };
  await import("../ts/live-socket.ts");

  htmx.createEventSource!("/acme/-/events");
  for (let i = 0; i < 5; i++) {
    sockets.at(-1).onclose({ code: 1006 });
    timers.at(-1)!(); // the reconnect
  }
  assert.deepEqual(timeout.mock.calls.map((c) => c.arguments), [[10000]]);
  sockets.at(-1).onclose({ code: 1006 });
  assert.equal(timeout.mock.callCount(), 1, "one check at a time");
  deadline.abort();
  await new Promise((r) => setImmediate(r));
  timers.at(-1)!();
  sockets.at(-1).onclose({ code: 1006 });
  assert.equal(timeout.mock.callCount(), 2, "the next failure asks again");

  // a check that throws at once still leaves the reconnect scheduled
  deadline.abort();
  timeout.mock.mockImplementation(() => {
    throw new Error("no AbortSignal.timeout");
  });
  await new Promise((r) => setImmediate(r));
  timers.at(-1)!();
  const before = timers.length;
  sockets.at(-1).onclose({ code: 1006 });
  assert.ok(timers.length > before, "a reconnect timer is set");
});
