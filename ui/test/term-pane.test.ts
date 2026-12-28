// node --test test/ (from ui/): term-pane with a ticket opens its shell with the
// ticket as the first frame, dials once, and says so when it cannot connect.
// A fake WebSocket and xterm stand in for the browser; the tile path is checked too.
import { mock, test } from "node:test";
import assert from "node:assert/strict";

const g = globalThis as Record<string, any>;
g.HTMLElement = class {};
let Ctor: new () => Record<string, any>;
g.customElements = { define: (_: string, c: typeof Ctor) => (Ctor = c) };
g.location = { href: "https://panel.test/", protocol: "https:" };
g.ResizeObserver = class {
  observe() {}
  disconnect() {}
};
g.FitAddon = { FitAddon: class { fit() {} } };

const sockets: any[] = [];
class FakeWS {
  static OPEN = 1;
  url: string;
  readyState = 0;
  binaryType = "";
  sent: any[] = [];
  closed = false;
  onopen: any = null;
  onmessage: any = null;
  onclose: any = null;
  constructor(url: string) {
    this.url = url;
    sockets.push(this);
  }
  send(d: string | Uint8Array) {
    this.sent.push(typeof d === "string" ? JSON.parse(d) : d);
  }
  close() {
    this.closed = true;
  }
}
g.WebSocket = FakeWS;

const terms: any[] = [];
g.Terminal = class {
  cols = 80;
  rows = 24;
  written: any[] = [];
  disposed = false;
  focused = false;
  opts: any;
  constructor(opts: any) {
    this.opts = opts;
    terms.push(this);
  }
  open() {}
  focus() {
    this.focused = true;
  }
  write(d: any) {
    this.written.push(d);
  }
  loadAddon() {}
  onData() {}
  onResize() {}
  dispose() {
    this.disposed = true;
  }
};

await import("../ts/term-pane.ts");

// one element with its attributes; connect() runs connectedCallback as the page would
function make(attrs: Record<string, string>, shell: any = null) {
  sockets.length = 0;
  terms.length = 0;
  const a = { ...attrs };
  const events: any[] = [];
  const el = Object.assign(new Ctor(), {
    isConnected: true,
    getAttribute: (k: string) => (k in a ? a[k] : null),
    setAttribute: (k: string, v: string) => (a[k] = v),
    closest: () => shell,
    style: {},
    removeAttribute: (k: string) => {
      delete a[k];
    },
    dispatchEvent: (e: any) => {
      events.push(e);
      return true;
    },
  });
  return {
    el,
    a,
    events,
    connect: () => (el.connectedCallback as () => void).call(el),
    disconnect: () => (el.disconnectedCallback as () => void).call(el),
  };
}

// a browser sets OPEN before it fires open
function up(ws: any) {
  ws.readyState = FakeWS.OPEN;
  ws.onopen({});
}

function lastSocket() {
  return sockets[sockets.length - 1];
}

test("a ticket is the first frame, before the resize, and the attribute is gone", () => {
  const p = make({ url: "/api/v1/terminal?container=c1", ticket: "T1" });
  p.connect();
  assert.equal("ticket" in p.a, false);
  const ws = lastSocket();
  assert.equal(ws.sent.length, 0);
  up(ws);
  assert.deepEqual(ws.sent[0], { type: "open", ticket: "T1" });
  assert.equal(ws.sent[1].type, "resize");
});

test("a second connectedCallback does not dial again", () => {
  const p = make({ url: "/x", ticket: "T1" });
  p.connect();
  p.disconnect();
  p.connect();
  assert.equal(sockets.length, 1);
});

test("term-closed fires once when the socket closes", () => {
  const p = make({ url: "/x", ticket: "T1" });
  p.connect();
  const ws = lastSocket();
  up(ws);
  ws.onclose({ code: 1000, reason: "" });
  assert.equal(p.events.length, 1);
  assert.equal(p.events[0].type, "term-closed");
  assert.equal(p.events[0].bubbles, true);
});

test("term-closed fires once when exit and close both arrive", () => {
  const p = make({ url: "/x", ticket: "T1" });
  p.connect();
  const ws = lastSocket();
  up(ws);
  ws.onmessage({ data: JSON.stringify({ type: "exit", code: 0 }) });
  ws.onclose({ code: 1000, reason: "" });
  assert.equal(p.events.length, 1);
});

test("a close before any bytes, with no exit frame, says could not connect", () => {
  const p = make({ url: "/x", ticket: "T1" });
  p.connect();
  const term = terms[terms.length - 1];
  const ws = lastSocket();
  up(ws);
  ws.onclose({ code: 1006, reason: "" });
  assert.ok(term.written.includes("\r\n[could not connect]\r\n"), JSON.stringify(term.written));
});

test("an exit frame before any bytes keeps the closed wording", () => {
  const p = make({ url: "/x", ticket: "T1" });
  p.connect();
  const term = terms[terms.length - 1];
  const ws = lastSocket();
  up(ws);
  ws.onmessage({ data: JSON.stringify({ type: "exit", code: 0, reason: "logged out" }) });
  ws.onclose({ code: 1000, reason: "" });
  assert.ok(term.written.includes("\r\n[closed: logged out]\r\n"), JSON.stringify(term.written));
  assert.equal(p.events.length, 1);
});

test("Opening shell shows until the first bytes, then the screen is cleared", () => {
  const p = make({ url: "/x", ticket: "T1" });
  p.connect();
  const term = terms[terms.length - 1];
  const ws = lastSocket();
  assert.equal(term.written[0], "Opening shell");
  up(ws);
  ws.onmessage({ data: new Uint8Array([104, 105]).buffer });
  assert.deepEqual(term.written.slice(1, 3), ["\x1b[2J\x1b[H", new Uint8Array([104, 105])]);
});

test("a ticketed shell has no cursor blink", () => {
  const p = make({ url: "/x", ticket: "T1" });
  p.connect();
  assert.equal(terms[terms.length - 1].opts.cursorBlink, false);
});

test("without a ticket the tile terminal is unchanged", () => {
  const p = make({ url: "/x" });
  p.connect();
  const term = terms[terms.length - 1];
  const ws = lastSocket();
  assert.equal(term.opts.cursorBlink, true);
  assert.equal(term.written.length, 0);
  up(ws);
  assert.equal(ws.sent.length, 1);
  assert.equal(ws.sent[0].type, "resize");
  ws.onclose({ code: 1006, reason: "" });
  assert.ok(term.written.includes("\r\n[disconnected]\r\n"), JSON.stringify(term.written));
  assert.equal(p.events.length, 0);
  // the tile still re-dials after a move, as before
  p.disconnect();
  p.connect();
  assert.equal(sockets.length, 2);
});

test("a revoked shell does not ask the page to refresh", () => {
  const p = make({ url: "/x", ticket: "T1" });
  p.connect();
  const ws = lastSocket();
  up(ws);
  ws.onmessage({ data: JSON.stringify({ type: "exit", code: 1, reason: "revoked" }) });
  ws.onclose({ code: 1008, reason: "" });
  assert.equal(p.events.length, 0);
});

test("term-closed waits while a dialog is open in the shell", () => {
  const dialog = { addEventListener: () => {} };
  const p = make({ url: "/x", ticket: "T1" }, { querySelector: (s: string) => (s === "dialog[open]" ? dialog : null) });
  p.connect();
  const ws = lastSocket();
  up(ws);
  ws.onclose({ code: 1000, reason: "" });
  assert.equal(p.events.length, 0);
});

// node's mock timers do not run a timer set inside a tick: advance 50 ms at a time
function run(ms: number) {
  for (let i = 0; i < ms / 50; i++) mock.timers.tick(50);
}

// stands in for a page where xterm never loads: counts each look for it
function noXterm() {
  const xterm = g.Terminal;
  let reads = 0;
  Object.defineProperty(g, "Terminal", { get: () => (reads++, undefined), configurable: true });
  mock.timers.enable({ apis: ["setTimeout"] });
  return {
    reads: () => reads,
    restore: () => {
      mock.timers.reset();
      Object.defineProperty(g, "Terminal", { value: xterm, writable: true, configurable: true });
    },
  };
}

test("a ticketed pane gives up when xterm never loads", () => {
  const x = noXterm();
  try {
    const p = make({ url: "/x", ticket: "T1" });
    p.connect();
    run(19_000);
    assert.equal(p.el.textContent, undefined);
    run(2_000);
    assert.equal(p.el.textContent, "The terminal could not load. Reload the page.");
    const seen = x.reads();
    run(5_000);
    assert.equal(x.reads(), seen);
    assert.equal(sockets.length, 0);
  } finally {
    x.restore();
  }
});

test("disconnect stops the xterm retry", () => {
  const x = noXterm();
  try {
    const p = make({ url: "/x", ticket: "T1" });
    p.connect();
    p.disconnect();
    const seen = x.reads();
    run(30_000);
    assert.equal(x.reads(), seen);
    assert.equal(p.el.textContent, undefined);
  } finally {
    x.restore();
  }
});

test("a ticketed shell takes focus once open, a tile does not", () => {
  const p = make({ url: "/x", ticket: "T1" });
  p.connect();
  // the password dialog is still modal while the pane lands: focus then is refused
  assert.equal(terms[terms.length - 1].focused, false);
  up(lastSocket());
  assert.equal(terms[terms.length - 1].focused, true);
  const t = make({ url: "/x" });
  t.connect();
  up(lastSocket());
  assert.equal(terms[terms.length - 1].focused, false);
});

test("the load failure text is an alert", () => {
  const x = noXterm();
  try {
    const p = make({ url: "/x", ticket: "T1" });
    p.connect();
    run(20_000);
    assert.equal(p.a.role, "alert");
  } finally {
    x.restore();
  }
});

// what the server puts in the words attribute (shellWords in nodeshell.templ)
const WORDS = JSON.stringify({
  "setting off": "Node shells were switched off.",
  "max time": "The 8 hour limit is reached.",
  "setting not readable": "The panel could not read its settings.",
  idle: "Closed after 15 minutes without input.",
  revoked: "Your access ended.",
  "panel restart": "The panel restarted.",
  "node unreachable": "The node stopped answering.",
  "line lost": "The connection to the node was lost.",
});

test("a ticketed close shows one plain sentence per reason", () => {
  const cases: [string, string][] = [
    ["setting off", "Node shells were switched off."],
    ["max time", "The 8 hour limit is reached."],
    ["setting not readable", "The panel could not read its settings."],
    ["idle", "Closed after 15 minutes without input."],
    ["revoked", "Your access ended."],
    ["panel restart", "The panel restarted."],
    ["node unreachable", "The node stopped answering."],
    ["line lost", "The connection to the node was lost."],
  ];
  for (const [reason, text] of cases) {
    const p = make({ url: "/x", ticket: "T1", words: WORDS });
    p.connect();
    const term = terms[terms.length - 1];
    const ws = lastSocket();
    up(ws);
    ws.onmessage({ data: JSON.stringify({ type: "exit", code: 1, reason }) });
    ws.onclose({ code: 1000, reason: "" });
    assert.ok(term.written.includes(`\r\n${text}\r\n`), `${reason}: ${JSON.stringify(term.written)}`);
  }
});

test("a ticketed close with an unknown reason shows it as the log does", () => {
  const p = make({ url: "/x", ticket: "T1" });
  p.connect();
  const term = terms[terms.length - 1];
  const ws = lastSocket();
  up(ws);
  ws.onmessage({ data: JSON.stringify({ type: "exit", code: 1, reason: "disk full" }) });
  ws.onclose({ code: 1000, reason: "" });
  assert.ok(term.written.includes("\r\n[closed: disk full]\r\n"), JSON.stringify(term.written));
});

test("an exit with code 0 and no reason shows [closed], another code shows its number", () => {
  for (const [ticketed, code, text] of [
    [true, 0, "[closed]"],
    [true, 7, "[closed: exit 7]"],
    [false, 0, "[closed]"],
    [false, 7, "[closed: exit 7]"],
  ] as [boolean, number, string][]) {
    const attrs: Record<string, string> = ticketed ? { url: "/x", ticket: "T1" } : { url: "/x" };
    const p = make(attrs);
    p.connect();
    const term = terms[terms.length - 1];
    const ws = lastSocket();
    up(ws);
    ws.onmessage({ data: JSON.stringify({ type: "exit", code }) });
    ws.onclose({ code: 1000, reason: "" });
    assert.ok(term.written.includes(`\r\n${text}\r\n`), `${ticketed} ${code}: ${JSON.stringify(term.written)}`);
  }
});

test("a dialog open at close sends term-closed once it closes unanswered", () => {
  let onClose: (() => void) | undefined;
  const dialog = { addEventListener: (t: string, f: () => void) => t === "close" && (onClose = f) };
  const p = make({ url: "/x", ticket: "T1" }, { querySelector: (q: string) => (q === "dialog[open]" ? dialog : null) });
  p.connect();
  const ws = lastSocket();
  up(ws);
  ws.onclose({ code: 1000, reason: "" });
  assert.equal(p.events.length, 0);
  onClose?.();
  assert.equal(p.events.length, 1);
  assert.equal(p.events[0].type, "term-closed");
});

