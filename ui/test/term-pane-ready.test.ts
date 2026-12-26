// node --test test/ (from ui/): term-pane holds keys and pastes until the server
// says the shell is ready, then sends them in order, or none of them.
import { test } from "node:test";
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

let ws: any;
g.WebSocket = class {
  static OPEN = 1;
  readyState = 0;
  binaryType = "";
  sent: any[] = [];
  onopen: any = null;
  onmessage: any = null;
  onclose: any = null;
  constructor() {
    ws = this;
  }
  send(d: string | Uint8Array) {
    this.sent.push(d);
  }
  close() {}
};

let type: (d: string) => void;
let shown = "";
g.Terminal = class {
  cols = 80;
  rows = 24;
  open() {}
  write(d: string) {
    shown += d;
  }
  loadAddon() {}
  onData(f: (d: string) => void) {
    type = f;
  }
  onResize() {}
  dispose() {}
};

await import("../ts/term-pane.ts");

function connect() {
  const el: any = Object.assign(new Ctor(), {
    isConnected: true,
    getAttribute: (k: string) => (k === "url" ? "/x" : null),
    closest: () => null,
    removeAttribute: () => {},
    dispatchEvent: () => true,
    style: {},
  });
  (el.connectedCallback as () => void).call(el);
  return el;
}

const up = () => {
  ws.readyState = 1;
  ws.onopen({});
};
const ready = () => ws.onmessage({ data: '{"type":"ready"}' });
// the terminal bytes sent, one string per frame; resizes left out
const keys = () => ws.sent.filter((d: unknown) => typeof d !== "string").map((b: Uint8Array) => new TextDecoder().decode(b));

test("keys typed before ready wait, and then go in order", () => {
  connect();
  type("a"); // still connecting
  up();
  type("b");
  assert.deepEqual(keys(), []);
  ready();
  type("c");
  assert.deepEqual(keys(), ["a", "b", "c"]);
});

test("a big paste goes in 32 KiB frames", () => {
  connect();
  up();
  type("x".repeat(70000));
  assert.deepEqual(keys(), [], "nothing before ready");
  ready();
  assert.deepEqual(keys().map((s: string) => s.length), [32768, 32768, 4464]);
});

test("over 1 MiB of held input is dropped whole, not in part, and the pane says so", () => {
  shown = "";
  connect();
  up();
  type("echo one\n");
  type("x".repeat(1 << 20));
  type("rm the tail\n");
  ready();
  assert.deepEqual(keys(), []);
  assert.match(shown, /paste too big, nothing was sent/);
  type("d");
  assert.deepEqual(keys(), ["d"]);
});

test("a reconnect after an exit does not show the old exit code", () => {
  shown = "";
  const el = connect();
  up();
  ready();
  const old = ws;
  old.onmessage({ data: '{"type":"exit","code":3}' });
  el.disconnectedCallback();
  el.connectedCallback();
  up();
  old.onmessage?.({ data: '{"type":"exit","code":7}' });
  ws.onclose({ code: 1006 });
  assert.match(shown, /\[disconnected\]\r\n$/);
  assert.doesNotMatch(shown, /exit 3|exit 7/);
});
