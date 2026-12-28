// node --test test/ (from ui/): the live socket behind htmx.createEventSource, driven by a
// fake WebSocket and a fake clock. Every page object of one test shares the store and clock.
import { test } from "node:test";
import assert from "node:assert/strict";
import { Live } from "../ts/live-socket.ts";

class FakeWS {
  url: string;
  sent: any[] = [];
  closed = false;
  onopen: any = null;
  onmessage: any = null;
  onclose: any = null;
  onerror: any = null;
  constructor(url: string) {
    this.url = url;
  }
  send(s: string) {
    this.sent.push(JSON.parse(s));
  }
  close() {
    this.closed = true;
  }
  up() {
    this.onopen?.({});
  }
  frame(f: object) {
    this.onmessage?.({ data: JSON.stringify(f) });
  }
  drop(code = 1006) {
    this.onclose?.({ code });
  }
  // a browser fires error, then close, for one failed socket
  failThenClose(code: number) {
    this.onerror?.({});
    this.onclose?.({ code });
  }
}

class FakeNative {
  url: string;
  readyState = 0;
  closed = false;
  onopen: any = null;
  onerror: any = null;
  listeners: Array<[string, (e: any) => void]> = [];
  constructor(url: string) {
    this.url = url;
  }
  addEventListener(n: string, f: (e: any) => void) {
    this.listeners.push([n, f]);
  }
  removeEventListener() {}
  close() {
    this.closed = true;
    this.readyState = 2;
  }
  emit(n: string, data: string) {
    for (const [k, f] of this.listeners) if (k === n) f({ type: n, data, lastEventId: "" });
  }
}

function world() {
  return {
    sockets: [] as FakeWS[],
    natives: [] as FakeNative[],
    timers: [] as { id: number; at: number; f: () => void }[],
    delays: [] as number[],
    store: new Map<string, string>(), // sessionStorage
    local: new Map<string, string>(), // localStorage
    now: 0,
    seq: 0,
    reloads: 0,
    bars: 0,
    unbars: 0,
    busy: false,
    liveWs: true,
    answer: true as true | false | "hold" | "reject", // what the panel check says
    asks: 0,
    holds: [] as Array<(v: boolean) => void>,
  };
}
type World = ReturnType<typeof world>;

function page(w: World, path = "/acme/x") {
  return {
    WS: function (url: string) {
      const s = new FakeWS(url);
      w.sockets.push(s);
      return s;
    },
    setTimeout(f: () => void, ms: number) {
      w.delays.push(ms);
      w.timers.push({ id: ++w.seq, at: w.now + ms, f });
      return w.seq;
    },
    clearTimeout(id: number) {
      w.timers = w.timers.filter((t) => t.id !== id);
    },
    random: () => 0,
    alive(): Promise<boolean> {
      w.asks++;
      if (w.answer === "hold") return new Promise<boolean>((resolve) => w.holds.push(resolve));
      if (w.answer === "reject") return Promise.reject(new Error("no panel"));
      return Promise.resolve(w.answer);
    },
    store: {
      getItem: (k: string) => w.store.get(k) ?? null,
      setItem: (k: string, v: string) => void w.store.set(k, v),
    },
    local: {
      getItem: (k: string) => w.local.get(k) ?? null,
      setItem: (k: string, v: string) => void w.local.set(k, v),
    },
    now: () => w.now,
    path,
    reload: () => void w.reloads++,
    bar: (show: boolean) => void (show ? w.bars++ : w.unbars++),
    busy: () => w.busy,
    native(url: string) {
      const n = new FakeNative(url);
      w.natives.push(n);
      return n;
    },
    liveWs: () => w.liveWs,
  };
}

// move the clock on, firing the timers that come due, in order
function run(w: World, ms: number) {
  const end = w.now + ms;
  for (;;) {
    const due = w.timers.filter((t) => t.at <= end).sort((a, b) => a.at - b.at || a.id - b.id)[0];
    if (!due) break;
    w.timers = w.timers.filter((t) => t !== due);
    w.now = due.at;
    due.f();
  }
  w.now = end;
}

// lets the promise callbacks of the panel check run
const tick = () => new Promise((r) => setImmediate(r));

const URL = "wss://stackr.test/-/live/ui?v=1";
const SRC = "/acme/-/events?n=3";
const subs = (s: FakeWS) => s.sent.filter((m) => m.op === "sub");
const last = (w: World) => w.sockets[w.sockets.length - 1];
const open = (id: number, kind = "canvas") => ({ op: "open", id, kind });
const ev = (id: number, event: string, data: string, extra: object = {}) => ({ op: "event", id, kind: "canvas", event, data, ...extra });
const closed = (id: number, status: number) => ({ op: "closed", id, status });

// one live source on one socket, the socket up and the stream open (id 1)
function opened(w: World, path?: string) {
  const live = new Live(page(w, path), URL);
  const src: any = live.create(SRC);
  const s = last(w);
  s.up();
  s.frame(open(1));
  return { live, src, s };
}

test("two sources share one socket, opened by the first subscription", () => {
  const w = world();
  const live = new Live(page(w), URL);
  assert.equal(w.sockets.length, 0, "no socket before a stream asks");
  live.create("/acme/-/events");
  live.create("/connectors/live");
  assert.equal(w.sockets.length, 1);
  w.sockets[0].up();
  assert.deepEqual(subs(w.sockets[0]).map((m) => m.url), ["/acme/-/events", "/connectors/live"]);
});

test("open: readyState 1 and onopen", () => {
  const w = world();
  const live = new Live(page(w), URL);
  const src: any = live.create(SRC);
  let opens = 0;
  src.onopen = () => opens++;
  w.sockets[0].up();
  w.sockets[0].frame(open(1));
  assert.equal(src.readyState, 1);
  assert.equal(opens, 1);
});

test("event frame: dispatched by name as a MessageEvent-like object, with lastEventId", () => {
  const w = world();
  const { src, s } = opened(w);
  const got: object[] = [];
  src.addEventListener("graph", (e: object) => got.push(e));
  s.frame(ev(1, "graph", "<div>a</div>", { last: "abc" }));
  s.frame(ev(1, "traffic", "<p>b</p>"));
  assert.deepEqual(got, [{ type: "graph", data: "<div>a</div>", lastEventId: "abc" }]);
});

test("socket dropped: onerror at state 0, reconnect after 0.5 s, then subscribe again", () => {
  const w = world();
  const { src, s } = opened(w);
  const states: number[] = [];
  src.onerror = () => states.push(src.readyState);
  s.drop();
  assert.deepEqual(states, [0]);
  run(w, 499);
  assert.equal(w.sockets.length, 1);
  run(w, 1);
  assert.equal(w.sockets.length, 2);
  w.sockets[1].up();
  assert.equal(subs(w.sockets[1]).length, 1);
});

test("closed with status 0: onerror at state 0, subscribes again after 0.5 s, no reload", () => {
  const w = world();
  const { src, s } = opened(w);
  const states: number[] = [];
  src.onerror = () => states.push(src.readyState);
  s.frame(closed(1, 0));
  assert.deepEqual(states, [0]);
  run(w, 499);
  assert.equal(subs(s).length, 1);
  run(w, 1);
  assert.deepEqual(subs(s).map((m) => m.id), [1, 2]);
  assert.equal(w.reloads, 0);
});

test("closed 503 after open: backoff resubscribe, no reload, no bar, no login", () => {
  const w = world();
  const { s } = opened(w);
  s.frame(closed(1, 503));
  run(w, 500);
  assert.equal(subs(s).length, 2);
  assert.deepEqual([w.reloads, w.bars, s.closed], [0, 0, false]);
});

test("closed 429 before any open: backs off 0.5, 1, 2, 4, 4 s, for ever", () => {
  const w = world();
  const live = new Live(page(w), URL);
  live.create(SRC);
  const s = last(w);
  s.up();
  for (let i = 0; i < 5; i++) {
    s.frame(closed(i + 1, 429));
    run(w, 4000);
  }
  assert.deepEqual(w.delays.filter((d) => d < 10000), [500, 1000, 2000, 4000, 4000]);
  assert.equal(w.reloads, 0);
});

test("unknown events are ignored: 1000 of them give no resubscribe, a known event after them arrives", () => {
  const w = world();
  const { src, s } = opened(w);
  const got: string[] = [];
  src.addEventListener("graph", (e: any) => got.push(e.data));
  for (let i = 0; i < 1000; i++) s.frame(ev(1, "nope" + i, "x"));
  assert.equal(subs(s).length, 1, "no resubscribe");
  assert.equal(src.readyState, 1);
  s.frame(ev(1, "graph", "<p>ok</p>"));
  assert.deepEqual(got, ["<p>ok</p>"]);
});

test("closed 401: login reload at once, also when busy", () => {
  const w = world();
  const { s } = opened(w);
  w.busy = true;
  s.frame(closed(1, 401));
  assert.deepEqual([w.reloads, w.bars], [1, 0]);
  assert.equal(s.closed, true);
});

test("close code 4401: login reload at once, also when busy", () => {
  const w = world();
  const { s } = opened(w);
  w.busy = true;
  s.drop(4401);
  assert.deepEqual([w.reloads, w.bars], [1, 0]);
});

test("closed 0 then 401 on the resubscribe: login reload", () => {
  const w = world();
  const { s } = opened(w);
  s.frame(closed(1, 0));
  run(w, 500);
  s.frame(closed(2, 401));
  assert.equal(w.reloads, 1);
});

test("closed 0 then 403 on the resubscribe: one reload", () => {
  const w = world();
  const { s } = opened(w);
  s.frame(closed(1, 0));
  run(w, 500);
  s.frame(closed(2, 403));
  assert.equal(w.reloads, 1);
  assert.equal(w.bars, 0);
});

test("open then closed 404: one reload; a new page object inside 60 s with the same store gets the bar", () => {
  const w = world();
  const { s } = opened(w);
  s.frame(closed(1, 404));
  assert.deepEqual([w.reloads, w.bars], [1, 0]);
  const { s: s2 } = opened(w);
  s2.frame(closed(1, 404));
  assert.deepEqual([w.reloads, w.bars], [1, 1]);
});

test("busy: open then closed 404 shows the bar, no reload", () => {
  const w = world();
  w.busy = true;
  const { s } = opened(w);
  s.frame(closed(1, 404));
  assert.deepEqual([w.reloads, w.bars], [0, 1]);
});

test("never open then 403: no reload, retry after 30 s", () => {
  const w = world();
  const live = new Live(page(w), URL);
  live.create(SRC);
  const s = last(w);
  s.up();
  s.frame(closed(1, 403));
  assert.equal(w.reloads, 0);
  run(w, 29999);
  assert.equal(subs(s).length, 1);
  run(w, 1);
  assert.equal(subs(s).length, 2);
  assert.equal(w.reloads, 0);
});

for (const code of [1008, 4400]) {
  test(`close code ${code}: stop everything, reload once, stay stopped at state 0`, () => {
    const w = world();
    const { src, s } = opened(w);
    const states: number[] = [];
    src.onerror = () => states.push(src.readyState);
    s.drop(code);
    assert.deepEqual(states, [0]);
    assert.equal(w.reloads, 1);
    run(w, 60000);
    assert.equal(w.sockets.length, 1, "no reconnect");
    assert.equal(src.readyState, 0);
  });
}

test("close(): sends unsub, no onerror, state 2", () => {
  const w = world();
  const { src, s } = opened(w);
  let errors = 0;
  src.onerror = () => errors++;
  src.close();
  assert.deepEqual(s.sent.at(-1), { op: "unsub", id: 1 });
  assert.equal(errors, 0);
  assert.equal(src.readyState, 2);
  s.drop();
  run(w, 60000);
  assert.equal(subs(s).length, 1, "no resubscribe");
  assert.equal(w.sockets.length, 1, "no socket for a page with no live stream");
  assert.equal(src.readyState, 2, "a socket drop after close() leaves state 2");
  assert.equal(errors, 0);
});

test("onerror never reports state 2, whatever the cause", () => {
  const w = world();
  const { src, s } = opened(w);
  const states: number[] = [];
  src.onerror = () => states.push(src.readyState);
  s.frame(closed(1, 503));
  run(w, 500);
  s.frame(closed(2, 500));
  s.drop();
  assert.deepEqual(states, [0, 0, 0]);
});

test("a retry timer and a socket reopen together give one subscribe, not two", () => {
  const w = world();
  const { s } = opened(w);
  s.frame(closed(1, 503));
  s.drop();
  run(w, 500);
  const s2 = last(w);
  s2.up();
  run(w, 10000);
  assert.equal(subs(s2).length, 1);
});

test("a frame for a closed id and a frame of an older generation are ignored", () => {
  const w = world();
  const { src, s } = opened(w);
  const got: string[] = [];
  src.addEventListener("graph", (e: any) => got.push(e.data));
  s.frame(closed(1, 503));
  s.frame(ev(1, "graph", "closed id"));
  s.drop();
  run(w, 500);
  const s2 = last(w);
  s2.up();
  s2.frame(open(2));
  s.frame(ev(2, "graph", "older generation"));
  s2.frame(ev(2, "graph", "current"));
  assert.deepEqual(got, ["current"]);
});

test("last is sent on resubscribe, and only once one was seen", () => {
  const w = world();
  const { src, s } = opened(w);
  src.addEventListener("graph", () => {});
  assert.equal("last" in subs(s)[0], false);
  s.frame(ev(1, "graph", "a", { last: "e7" }));
  s.drop();
  run(w, 500);
  const s2 = last(w);
  s2.up();
  assert.equal(subs(s2)[0].last, "e7");
});

test("an event nobody listens for does not move last: a reconnect does not skip what the tab never showed", () => {
  const w = world();
  const { src, s } = opened(w);
  src.addEventListener("graph", () => {});
  s.frame(ev(1, "graph", "a", { last: "e7" }));
  s.frame(ev(1, "traffic", "b", { last: "e8" }));
  s.drop();
  run(w, 500);
  const s2 = last(w);
  s2.up();
  assert.equal(subs(s2)[0].last, "e7");
});

test("resubscribe order is the order the streams were first made", () => {
  const w = world();
  const live = new Live(page(w), URL);
  live.create("/a/-/events");
  live.create("/b/-/events");
  live.create("/c/-/events");
  w.sockets[0].up();
  w.sockets[0].drop();
  run(w, 500);
  w.sockets[1].up();
  assert.deepEqual(subs(w.sockets[1]).map((m) => m.url), ["/a/-/events", "/b/-/events", "/c/-/events"]);
});

test("open, then closed 0 at once, again and again: the backoff reaches 4 s", () => {
  const w = world();
  const { s } = opened(w);
  for (const wait of [500, 1000, 2000, 4000, 4000]) {
    const id = subs(s).length;
    s.frame(open(id));
    s.frame(closed(id, 0));
    const before = subs(s).length;
    run(w, wait - 1);
    assert.equal(subs(s).length, before, `no resubscribe before ${wait} ms`);
    run(w, 1);
    assert.equal(subs(s).length, before + 1, `resubscribe at ${wait} ms`);
  }
});

// the reload this test used to expect is gone: the fallback happens in place and is remembered
test("five failed connects: native in place, no reload; the next page is native at once, for an hour", async () => {
  const w = world();
  const first: any = new Live(page(w), URL).create(SRC);
  let opens = 0;
  const got: string[] = [];
  first.onopen = () => opens++;
  first.addEventListener("graph", (e: any) => got.push(e.data));
  await drops(w, 6);
  assert.deepEqual([w.reloads, w.bars, w.natives.length], [0, 0, 1], "the existing stream became native");
  const n = w.natives[0];
  n.onopen({});
  n.emit("graph", "forwarded");
  assert.deepEqual([opens, got, first.readyState], [1, ["forwarded"], 0]);
  first.close();
  assert.deepEqual([n.closed, first.readyState], [true, 2], "close and readyState are the EventSource's");

  const sockets = w.sockets.length;
  const next = new Live(page(w), URL);
  next.create(SRC);
  next.create(LOG);
  assert.deepEqual([w.sockets.length, w.natives.length], [sockets, 3], "no connect is tried, logs included");
  w.now += 3600000;
  next.create(SRC);
  assert.equal(w.sockets.length, sockets + 1, "an hour later the open page tries the socket again");
  assert.equal(w.natives[1].closed, false, "what it has open stays native");
  new Live(page(w), URL).create(SRC);
  assert.equal(w.sockets.length, sockets + 2, "and so does a new page");
});

test("the page that fell back uses sockets again after the hour, and can fall back again", async () => {
  const w = world();
  const live = new Live(page(w), URL);
  live.create(SRC);
  await drops(w, 6);
  live.moved();
  assert.deepEqual([w.reloads, w.bars], [0, 0], "a page on event streams is not dead");
  w.now += 3600000;
  const s: any = live.create(SRC);
  last(w).up();
  last(w).frame(open(subs(last(w))[0].id));
  assert.equal(s.readyState, 1, "the new stream is live on a socket");
  assert.deepEqual([w.natives.length, w.natives[0].closed], [1, false]);
  last(w).drop();
  run(w, 4000);
  await drops(w, 6);
  assert.deepEqual([w.natives.length, w.reloads, w.bars], [2, 0, 0], "blocked again: native again");
});

test("a proxy that accepts, sends JSON of its own and drops still leads to the fallback", async () => {
  const w = world();
  new Live(page(w), URL).create(SRC);
  for (let i = 0; i < 7; i++) {
    last(w).up();
    last(w).frame({ op: "ping" });
    last(w).drop();
    await tick();
    run(w, 4000);
  }
  assert.equal(w.natives.length, 1);
});

test("five failed connects while busy: no reload, native EventSources at once", async () => {
  const w = world();
  w.busy = true;
  new Live(page(w), URL).create(SRC);
  await drops(w, 6);
  assert.deepEqual([w.reloads, w.natives.length], [0, 1]);
});

test("a remembered logs fallback leaves the ui socket alone", async () => {
  const w = world();
  new Live(page(w), URL).create(LOG);
  await drops(w, 6);
  const sockets = w.sockets.length;
  const next = new Live(page(w), URL);
  next.create(LOG);
  assert.deepEqual([w.sockets.length, w.natives.length], [sockets, 2]);
  next.create(SRC);
  assert.equal(w.sockets.length, sockets + 1);
});

test("storage that throws: the fallback still happens, nothing is remembered", async () => {
  const w = world();
  const broken = () => {
    throw new Error("denied");
  };
  const env = () => ({ ...page(w), local: { getItem: broken, setItem: broken } });
  new Live(env(), URL).create(SRC);
  await drops(w, 6);
  assert.equal(w.natives.length, 1);
  const sockets = w.sockets.length;
  new Live(env(), URL).create(SRC);
  assert.equal(w.sockets.length, sockets + 1);
});

test("after a ui fallback another page path asks for no reload and no bar", async () => {
  const w = world();
  w.busy = true;
  const live = new Live(page(w), URL);
  live.create(LOG);
  last(w).drop(1008);
  live.create(SRC);
  await drops(w, 6);
  assert.equal(w.natives.length, 1);
  w.busy = false;
  (live.env as { path: string }).path = "/acme/y";
  live.logs = null;
  live.moved();
  assert.deepEqual([w.reloads, w.bars, w.unbars], [0, 1, 1]);
});

// five failures in a row, each followed by the clock moving on, as a panel that stays down
async function fiveDown(w: World, live: Live) {
  live.create(SRC);
  for (let i = 0; i < 5; i++) {
    last(w).drop();
    await tick();
    run(w, 4000);
  }
}

test("five failed connects, panel check says no: no reload, retries on the normal backoff", async () => {
  const w = world();
  w.answer = false;
  await fiveDown(w, new Live(page(w), URL));
  assert.equal(w.asks, 1);
  assert.deepEqual([w.reloads, w.natives.length], [0, 0]);
  assert.equal(w.sockets.length, 6, "still retrying after the fifth failure");
  last(w).drop();
  await tick();
  assert.equal(w.asks, 2, "asked again at the next failure");
  assert.equal(w.reloads, 0);
});

test("panel check that rejects counts as no", async () => {
  const w = world();
  w.answer = "reject";
  await fiveDown(w, new Live(page(w), URL));
  assert.deepEqual([w.reloads, w.natives.length, w.asks], [0, 0, 1]);
});

// n failures in a row on whatever socket was made last, the clock moving on after each
async function drops(w: World, n: number) {
  for (let i = 0; i < n; i++) {
    last(w).drop();
    await tick();
    run(w, 4000);
  }
}

test("a panel yes alone is not fallback: the next connect succeeds, nothing reloads, streams resubscribe", async () => {
  for (const busy of [false, true]) {
    const w = world();
    w.busy = busy;
    const src: any = new Live(page(w), URL).create(SRC);
    await drops(w, 5);
    assert.deepEqual([w.reloads, w.natives.length], [0, 0], `busy ${busy}: after the yes`);
    last(w).up();
    last(w).frame(open(1));
    assert.equal(subs(last(w)).length, 1, `busy ${busy}: resubscribed`);
    assert.equal(src.readyState, 1);
    assert.deepEqual([w.reloads, w.natives.length], [0, 0], `busy ${busy}: after the connect`);
  }
});

test("the panel answers yes but sockets keep failing: the second yes falls back, ui and logs sockets", async () => {
  const w = world();
  w.busy = true;
  const live = new Live(page(w), URL);
  const ui: any = live.create(SRC);
  await drops(w, 5);
  assert.deepEqual([w.reloads, w.natives.length], [0, 0], "one yes is not enough");
  await drops(w, 1);
  assert.deepEqual([w.reloads, w.natives.length], [0, 1], "the second yes falls back");
  assert.equal(ui.readyState, 0);

  const lw = world();
  const live2 = new Live(page(lw), URL);
  const ui2: any = live2.create(SRC);
  lw.sockets[0].up();
  lw.sockets[0].frame(open(1));
  const logs: any = live2.create(LOG);
  await drops(lw, 5);
  assert.equal(lw.natives.length, 0, "logs: one yes is not enough");
  await drops(lw, 1);
  assert.equal(lw.natives.length, 1, "logs: the second yes falls back");
  assert.equal(logs.readyState, 0);
  assert.equal(ui2.readyState, 1, "the ui socket is untouched");
  assert.equal(lw.reloads, 0);
});

test("yes, a failed connect, no, yes: no fallback yet", async () => {
  const w = world();
  const src: any = new Live(page(w), URL).create(SRC);
  await drops(w, 5);
  w.answer = false;
  await drops(w, 1);
  w.answer = true;
  await drops(w, 1);
  assert.deepEqual([w.reloads, w.natives.length, src.readyState], [0, 0, 0]);
});

test("while the panel check runs, a further failure starts no second check", async () => {
  const w = world();
  w.answer = "hold";
  const live = new Live(page(w), URL);
  await fiveDown(w, live);
  last(w).drop();
  await tick();
  assert.equal(w.asks, 1, "no second check");
  assert.equal(w.reloads, 0);
});

test("a panel check answered after the socket opened is ignored", async () => {
  const w = world();
  w.answer = "hold";
  await fiveDown(w, new Live(page(w), URL));
  last(w).up();
  last(w).frame(open(1));
  w.holds[0](true);
  await tick();
  w.answer = true;
  await drops(w, 6); // five failures again, and one yes
  assert.deepEqual([w.reloads, w.natives.length], [0, 0]);
});

test("a panel check answered after a further failed connect counts as the first yes", async () => {
  const w = world();
  w.answer = "hold";
  await fiveDown(w, new Live(page(w), URL));
  await drops(w, 1);
  w.holds[0](true);
  await tick();
  assert.equal(w.natives.length, 0, "one yes is not enough");
  await drops(w, 1);
  assert.equal(w.holds.length, 2);
  w.holds[1](true);
  await tick();
  assert.equal(w.natives.length, 1, "the next yes falls back");
});

test("a panel check answered after a socket worked and dropped again counts for nothing", async () => {
  const w = world();
  w.answer = "hold";
  await fiveDown(w, new Live(page(w), URL));
  last(w).up();
  last(w).frame(open(1));
  await drops(w, 1);
  w.holds[0](true);
  await tick();
  w.answer = true;
  await drops(w, 5);
  assert.deepEqual([w.reloads, w.natives.length], [0, 0], "the next yes is the first one");
  await drops(w, 1);
  assert.equal(w.natives.length, 1);
});

test("a panel check answered after stop is ignored", async () => {
  const w = world();
  w.answer = "hold";
  await fiveDown(w, new Live(page(w), URL));
  last(w).drop(1008);
  assert.equal(w.reloads, 1, "the stop reloads once");
  w.holds[0](true);
  await tick();
  assert.deepEqual([w.reloads, w.natives.length], [1, 0]);
});

test("browser fires error then close: the close code is kept", () => {
  const w = world();
  const { s } = opened(w);
  s.failThenClose(1008);
  assert.equal(w.reloads, 1, "1008 from the close event, not swallowed by the error");
});

test("a closed stream leaves the socket's list", () => {
  const w = world();
  const live = new Live(page(w), URL);
  const a: any = live.create("/a/-/events");
  live.create("/b/-/events");
  assert.equal(live.conn!.sources.length, 2);
  a.close();
  assert.equal(live.conn!.sources.length, 1);
});

test("onerror of the first stream closes the second: the second hears nothing and is not subscribed", () => {
  const w = world();
  const live = new Live(page(w), URL);
  const a: any = live.create("/a/-/events");
  const b: any = live.create("/b/-/events");
  w.sockets[0].up();
  let bErrors = 0;
  b.onerror = () => bErrors++;
  a.onerror = () => b.close();
  w.sockets[0].drop();
  assert.equal(bErrors, 0);
  run(w, 500);
  const s2 = last(w);
  s2.up();
  assert.deepEqual(subs(s2).map((m) => m.url), ["/a/-/events"]);
  assert.equal(bErrors, 0);
});

test("a proxy that accepts and drops at once: the reconnect backs off, then native", async () => {
  const w = world();
  const live = new Live(page(w), URL);
  live.create(SRC);
  w.sockets[0].up();
  w.sockets[0].drop();
  run(w, 499);
  assert.equal(w.sockets.length, 1);
  run(w, 1);
  w.sockets[1].up();
  w.sockets[1].drop();
  run(w, 999);
  assert.equal(w.sockets.length, 2, "1 s wait, not the 0.5 s of a reset");
  run(w, 1);
  assert.equal(w.sockets.length, 3);
  // two drops so far; four more, each accepted first
  for (let i = 0; i < 4; i++) {
    assert.equal(w.natives.length, 0, `not yet after ${i + 2} drops`);
    last(w).up();
    last(w).drop();
    await tick();
    run(w, 4000);
  }
  assert.deepEqual([w.natives.length, w.reloads], [1, 0]);
});

test("a frame that is no JSON with a string op does not make a connect count as working", async () => {
  const w = world();
  new Live(page(w), URL).create(SRC);
  for (let i = 0; i < 6; i++) {
    last(w).up();
    last(w).onmessage({ data: ["<html>", "null", "{}", '{"op":1}'][i % 4] });
    last(w).drop();
    await tick();
    run(w, 4000);
  }
  assert.equal(w.natives.length, 1);
});

test("4429 after the upgrade: no failure, retry in 30 s", async () => {
  const w = world();
  new Live(page(w), URL).create(SRC);
  for (let i = 0; i < 8; i++) {
    last(w).up();
    last(w).drop(4429);
    await tick();
    run(w, 30000);
  }
  assert.deepEqual([w.natives.length, w.asks, w.sockets.length], [0, 0, 9]);
});

test("a panel restart: sockets worked, then failed connects while health says no, no fallback", async () => {
  const w = world();
  opened(w);
  w.answer = false;
  await drops(w, 20);
  assert.deepEqual([w.reloads, w.bars, w.natives.length], [0, 0, 0]);
});

test("the first message of a connection resets the reconnect backoff", () => {
  const w = world();
  const live = new Live(page(w), URL);
  live.create(SRC);
  w.sockets[0].up();
  w.sockets[0].drop();
  run(w, 500);
  w.sockets[1].up();
  w.sockets[1].frame(open(2));
  w.sockets[1].drop();
  run(w, 499);
  assert.equal(w.sockets.length, 2);
  run(w, 1);
  assert.equal(w.sockets.length, 3, "back at 0.5 s after a message");
});

test("an event without its own id carries the last id seen", () => {
  const w = world();
  const { src, s } = opened(w);
  const ids: string[] = [];
  src.addEventListener("graph", (e: any) => ids.push(e.lastEventId));
  s.frame(ev(1, "graph", "a"));
  s.frame(ev(1, "graph", "b", { last: "e1" }));
  s.frame(ev(1, "graph", "c"));
  assert.deepEqual(ids, ["", "e1", "e1"]);
});

test("a stream made after the socket gave up gets one async onerror, then nothing", () => {
  const w = world();
  const { live, s } = opened(w);
  s.drop(1008);
  const b: any = live.create("/b/-/events");
  const errs: number[] = [];
  b.onerror = () => errs.push(b.readyState);
  assert.equal(errs.length, 0, "not synchronous");
  run(w, 0);
  assert.deepEqual(errs, [0]);
  run(w, 60000);
  assert.equal(errs.length, 1, "no retry");
});

test("the path decides the transport: the query is ignored, an unlisted path is native", () => {
  const w = world();
  const live = new Live(page(w), URL);
  live.create("/acme/-/events?n=3");
  assert.equal(w.sockets.length, 1);
  live.create("/acme/feed?/events");
  assert.equal(w.natives.length, 1);
  assert.equal(w.sockets.length, 1);
});

test("an empty or missing list never opens a socket", () => {
  const w = world();
  w.liveWs = false;
  const live = new Live(page(w), URL);
  live.create(SRC);
  assert.equal(w.sockets.length, 0);
  assert.equal(w.natives.length, 1);
});

test("a stream that opens and is closed at once does not reset the backoff", () => {
  const w = world();
  const { s } = opened(w);
  s.frame(closed(1, 0));
  run(w, 500);
  s.frame(open(2));
  run(w, 500);
  s.frame(closed(2, 0));
  run(w, 999);
  assert.equal(subs(s).length, 2, "the 1 s healthy mark never came: still the doubled wait");
  run(w, 1);
  assert.equal(subs(s).length, 3);
});

test("bfcache restore: resume connects at once, on a fresh socket", () => {
  const w = world();
  const { live, s } = opened(w);
  live.resume();
  assert.equal(s.closed, true);
  assert.equal(w.sockets.length, 2);
  w.sockets[1].up();
  assert.equal(subs(w.sockets[1]).length, 1);
});

test("a stream made inside an onerror handler does not open a second socket", () => {
  const w = world();
  const { live, src, s } = opened(w);
  src.onerror = () => {
    src.onerror = null;
    live.create("/b/-/events");
  };
  s.drop();
  run(w, 4000);
  assert.equal(w.sockets.length, 2, "the dropped socket and one new one");
});

test("open, one event, then closed 503, again and again: the backoff reaches 4 s", () => {
  const w = world();
  const { s } = opened(w);
  for (const wait of [500, 1000, 2000, 4000, 4000]) {
    const id = subs(s).length;
    s.frame(open(id));
    s.frame(ev(id, "graph", "x"));
    s.frame(closed(id, 503));
    const before = subs(s).length;
    run(w, wait - 1);
    assert.equal(subs(s).length, before, `no resubscribe before ${wait} ms`);
    run(w, 1);
    assert.equal(subs(s).length, before + 1, `resubscribe at ${wait} ms`);
  }
});

test("the bar goes with the page it was for, and the next page asks for itself", () => {
  const w = world();
  w.busy = true;
  const { live, s } = opened(w);
  s.frame(closed(1, 404));
  live.moved(); // a swap on the same page (a drawer): the bar stays
  assert.deepEqual([w.bars, w.unbars], [1, 0]);
  (live.env as { path: string }).path = "/acme/y";
  live.moved();
  live.moved();
  assert.deepEqual([w.bars, w.unbars], [1, 1]);
  live.create("/acme/y/-/events");
  s.frame(open(2));
  s.frame(closed(2, 404));
  assert.deepEqual([w.reloads, w.bars], [0, 2]);
});

test("the server refused the socket under a form: the next page reloads once", () => {
  const w = world();
  w.busy = true;
  const { live, s } = opened(w);
  s.drop(1008);
  assert.deepEqual([w.reloads, w.bars], [0, 1]);
  w.busy = false;
  (live.env as { path: string }).path = "/acme/y";
  live.moved();
  live.moved();
  assert.deepEqual([w.reloads, w.unbars], [1, 1]);
});

const LOG = "/acme/tile/-/logs/stream?container=c1";
const logLine = (id: number, data: string, extra: object = {}) => ({ op: "event", id, kind: "logs", event: "line", data, ...extra });

test("log urls ride their own socket, the rest stay on the ui socket", () => {
  const w = world();
  const live = new Live(page(w), URL);
  live.create(SRC);
  live.create(LOG);
  assert.deepEqual(w.sockets.map((s) => s.url), [URL, "wss://stackr.test/-/live/logs?v=1"]);
  w.sockets[0].up();
  w.sockets[1].up();
  assert.deepEqual(subs(w.sockets[0]).map((m) => m.url), [SRC]);
  assert.deepEqual(subs(w.sockets[1]).map((m) => m.url), [LOG]);
});

test("the logs socket closes 5 s after its last stream went: a normal close, no error, no reconnect", () => {
  const w = world();
  const live = new Live(page(w), URL);
  const src: any = live.create(LOG);
  let errors = 0;
  src.onerror = () => errors++;
  const s = last(w);
  s.up();
  s.frame(open(1, "logs"));
  src.close();
  assert.deepEqual(s.sent.at(-1), { op: "unsub", id: 1 });
  run(w, 4999);
  assert.equal(s.closed, false, "still open at 4.999 s");
  run(w, 1);
  assert.equal(s.closed, true);
  s.drop(1000);
  assert.equal(errors, 0);
  assert.equal(w.sockets.length, 1, "no reconnect");
  assert.equal(w.timers.length, 0);
});

test("a log view added within the 5 s reuses the logs socket and keeps it open", () => {
  const w = world();
  const live = new Live(page(w), URL);
  const first: any = live.create(LOG);
  const s = last(w);
  s.up();
  s.frame(open(1, "logs"));
  first.close();
  run(w, 3000);
  live.create(LOG);
  assert.equal(w.sockets.length, 1, "the same socket");
  assert.equal(subs(s).length, 2);
  run(w, 5000);
  assert.equal(s.closed, false, "a view is on it, so it stays open");
});

test("a log view after the linger closed the socket opens a fresh one", () => {
  const w = world();
  const live = new Live(page(w), URL);
  const src: any = live.create(LOG);
  last(w).up();
  src.close();
  run(w, 5000);
  live.create(LOG);
  assert.equal(w.sockets.length, 2);
  assert.equal(w.sockets[1].url, "wss://stackr.test/-/live/logs?v=1");
});

test("a logs resubscribe carries the last id seen", () => {
  const w = world();
  const live = new Live(page(w), URL);
  const src: any = live.create(LOG);
  src.addEventListener("line", () => {});
  const s = last(w);
  s.up();
  s.frame(open(1, "logs"));
  s.frame(logLine(1, "<div>a</div>", { last: "c1|5|1" }));
  s.drop();
  run(w, 500);
  last(w).up();
  assert.equal(subs(last(w))[0].last, "c1|5|1");
});

test("five failed logs connects: no reload while the ui socket is fine, the log views go native", async () => {
  const w = world();
  const live = new Live(page(w), URL);
  const ui: any = live.create(SRC);
  w.sockets[0].up();
  w.sockets[0].frame(open(1));
  const logs: any = live.create(LOG);
  for (let i = 0; i < 6; i++) {
    last(w).drop();
    await tick();
    run(w, 4000);
  }
  assert.equal(w.reloads, 0);
  assert.equal(w.sockets[0].closed, false, "the ui socket is untouched");
  assert.equal(ui.readyState, 1);
  assert.equal(w.natives.length, 1, "the logs view became a native EventSource");
  assert.equal(logs.readyState, 0);
  live.create(LOG);
  assert.equal(w.natives.length, 2, "later log views are native too");
  assert.equal(w.reloads, 0);
});

test("login stops both sockets and reloads once", () => {
  const w = world();
  const live = new Live(page(w), URL);
  live.create(SRC);
  live.create(LOG);
  w.sockets[0].up();
  w.sockets[1].up();
  w.sockets[1].frame(open(1, "logs"));
  w.sockets[1].frame(closed(1, 401));
  assert.deepEqual([w.sockets[0].closed, w.sockets[1].closed, w.reloads], [true, true, 1]);
});

test("a refused logs socket stops the log views and leaves the ui socket open", () => {
  const w = world();
  const live = new Live(page(w), URL);
  const ui: any = live.create(SRC);
  live.create(LOG);
  w.sockets[0].up();
  w.sockets[0].frame(open(1));
  w.sockets[1].up();
  w.sockets[1].drop(1008);
  assert.equal(w.sockets[0].closed, false);
  assert.equal(ui.readyState, 1);
  assert.equal(w.reloads, 1);
});

test("bfcache restore: both sockets are connected again", () => {
  const w = world();
  const live = new Live(page(w), URL);
  live.create(SRC);
  live.create(LOG);
  w.sockets[0].up();
  w.sockets[1].up();
  live.resume();
  assert.deepEqual(w.sockets.map((s) => s.closed), [true, true, false, false]);
});

// the sockets are refused as they appear, the clock moving on in steps
async function refuse(w: World, ms: number) {
  const seen = new Set<FakeWS>();
  for (let t = 0; t < ms; t += 100) {
    run(w, 100);
    for (const s of w.sockets) if (!seen.has(s)) (seen.add(s), s.drop());
    await tick();
  }
}

test("a health check slower than 4 s still falls back: sockets refused the whole time", async () => {
  const w = world();
  w.answer = "hold";
  w.busy = true;
  const src: any = new Live(page(w), URL).create(SRC);
  await refuse(w, 8000);
  assert.equal(w.holds.length, 1, "five refusals start a check");
  await refuse(w, 5000);
  w.holds[0](true); // answered late; a connect was refused meanwhile
  await tick();
  await refuse(w, 4000);
  assert.equal(w.holds.length, 2, "the next refusal asks again");
  w.holds[1](true);
  await tick();
  assert.deepEqual([w.reloads, w.natives.length, src.readyState], [0, 1, 0]);
});

test("close 4429 (too many live sockets): no reload, no fallback, retries every 30 s, recovers when a socket opens", async () => {
  const w = world();
  const src: any = new Live(page(w), URL).create(SRC);
  for (let i = 0; i < 8; i++) {
    last(w).drop(4429);
    await tick();
    run(w, 30000);
  }
  assert.deepEqual([w.reloads, w.natives.length, w.asks], [0, 0, 0]);
  assert.deepEqual(w.delays.filter((d) => d !== 10000), Array(8).fill(30000), "10000 is the connect deadline");
  last(w).up();
  last(w).frame(open(1));
  assert.equal(src.readyState, 1);
  assert.deepEqual([w.reloads, w.natives.length], [0, 0]);
});

test("an open socket that hears nothing for 40 s is lost and reconnects at once", () => {
  const w = world();
  const { src, s } = opened(w);
  const states: number[] = [];
  src.onerror = () => states.push(src.readyState);
  run(w, 39000);
  assert.equal(w.sockets.length, 1, "not yet");
  run(w, 1000);
  assert.equal(w.sockets.length, 2, "reconnects at once");
  assert.equal(s.closed, true);
  assert.deepEqual(states, [0]);
});

test("a beat every 15 s keeps a quiet socket open", () => {
  const w = world();
  const { s } = opened(w);
  for (let i = 0; i < 6; i++) {
    run(w, 15000);
    s.frame({ op: "beat" });
  }
  assert.equal(w.sockets.length, 1);
});

test("a late close of the abandoned socket changes nothing", () => {
  const w = world();
  const { src, s } = opened(w);
  run(w, 40000);
  const fresh = last(w);
  s.drop();
  assert.equal(w.sockets.length, 2, "no third socket");
  assert.equal(fresh.closed, false);
  fresh.up();
  fresh.frame(open(2));
  assert.equal(src.readyState, 1);
  assert.equal(w.reloads, 0);
});

test("online or a visible tab after a sleep: a socket quiet for 40 s is reconnected at once", () => {
  const w = world();
  const live = new Live(page(w), URL);
  live.create(SRC);
  last(w).up();
  last(w).frame(open(1));
  w.now += 60000; // the timers did not run while the laptop slept
  live.check();
  assert.equal(w.sockets.length, 2);
});

test("a connect still pending after 10 s is closed and counts as failed", async () => {
  const w = world();
  const src: any = new Live(page(w), URL).create(SRC);
  let errors = 0;
  src.onerror = () => errors++;
  run(w, 9999);
  assert.equal(w.sockets[0].closed, false);
  run(w, 1);
  assert.deepEqual([w.sockets[0].closed, errors], [true, 1]);
  run(w, 500);
  assert.equal(w.sockets.length, 2);
  for (let i = 0; i < 5; i++) {
    run(w, 14000);
    await tick();
  }
  assert.equal(w.natives.length, 1, "hanging handshakes reach the fallback");
});

test("after a wake a handshake pending longer than the deadline is given up at once", () => {
  const w = world();
  const live = new Live(page(w), URL);
  live.create(SRC);
  w.now += 60000; // the timers did not run while the laptop slept
  live.check();
  assert.equal(w.sockets[0].closed, true);
  run(w, 500);
  assert.equal(w.sockets.length, 2);
});

test("park, login and resume leave no connect deadline behind", () => {
  const w = world();
  const live = new Live(page(w), URL);
  const src: any = live.create(LOG);
  src.close();
  run(w, 5000); // parked while still connecting
  assert.equal(w.timers.length, 0);
  live.create(SRC);
  live.resume();
  assert.equal(w.timers.length, 1, "the new socket's deadline only");
  live.login();
  assert.equal(w.timers.length, 0);
});

test("a throwing listener, onopen or onerror stops neither the others nor the reconnect", (t) => {
  const reported = t.mock.method(console, "error", () => {});
  const boom = () => {
    throw new Error("boom");
  };
  const w = world();
  const live = new Live(page(w), URL);
  const a: any = live.create("/a/-/events");
  const b: any = live.create("/b/-/events");
  let got = 0;
  let errors = 0;
  a.onopen = boom;
  a.onerror = boom;
  a.addEventListener("graph", boom);
  a.addEventListener("graph", () => got++);
  b.onerror = () => errors++;
  w.sockets[0].up();
  w.sockets[0].frame(open(1));
  w.sockets[0].frame(ev(1, "graph", "x"));
  w.sockets[0].drop();
  assert.deepEqual([got, errors, reported.mock.callCount()], [1, 1, 3]);
  run(w, 500);
  assert.equal(w.sockets.length, 2);
});

test("reset forgets the last id: a reconnect before the first new row sends no cursor", () => {
  const w = world();
  const src: any = new Live(page(w), URL).create(LOG);
  src.addEventListener("line", () => {});
  src.addEventListener("reset", () => {});
  last(w).up();
  last(w).frame(open(1, "logs"));
  last(w).frame(logLine(1, "a", { last: "c1|5|1" }));
  last(w).frame({ op: "event", id: 1, kind: "logs", event: "reset", data: "null" });
  last(w).drop();
  run(w, 500);
  last(w).up();
  assert.equal("last" in subs(last(w))[0], false);
});

// the server closes the view with 500 each time: the frame is over its limit
function tooBig(w: World, s: FakeWS, n: number) {
  for (let i = 0; i < n; i++) {
    const id = subs(s).at(-1).id;
    s.frame(open(id));
    s.frame(closed(id, 500));
    run(w, 4000);
  }
}

test("five closes with 500 in a row: the view halts and the bar shows, no reload", () => {
  const w = world();
  const { src, s } = opened(w);
  let errors = 0;
  src.onerror = () => errors++;
  tooBig(w, s, 4);
  assert.equal(w.bars, 0);
  tooBig(w, s, 1);
  assert.deepEqual([w.bars, w.reloads, errors, src.readyState], [1, 0, 5, 0]);
  const n = subs(s).length;
  run(w, 30000);
  assert.equal(subs(s).length, n, "no more retries");
  assert.equal(w.store.size, 0, "no reload stamp");
});

test("the 500 count: a healthy second or another status resets it, a new socket does not", () => {
  const w = world();
  const { s } = opened(w);
  tooBig(w, s, 4);
  s.frame(open(subs(s).at(-1).id));
  run(w, 1000);
  s.frame(closed(subs(s).at(-1).id, 500));
  run(w, 4000);
  tooBig(w, s, 3);
  s.frame(closed(subs(s).at(-1).id, 503));
  run(w, 4000);
  tooBig(w, s, 4);
  assert.equal(w.bars, 0);
  s.drop();
  run(w, 4000);
  last(w).up();
  tooBig(w, last(w), 1);
  assert.equal(w.bars, 1);
});
