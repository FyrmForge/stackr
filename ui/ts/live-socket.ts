// Browser side of the shared live sockets (/-/live/ui?v=1, and /-/live/logs?v=1
// for log views). htmx.createEventSource hands out one LiveSource per stream
// url. When <body data-live-ws> is present, streams whose path ends in one of
// WS_PATHS ride a socket; every other url gets a native EventSource. The
// classes take everything outside through Env, so the tests drive them with a
// fake socket and a fake clock. The bootstrap at the bottom only runs in a browser.

export type Listener = (e: { type: string; data: string; lastEventId: string }) => void;

// onclose always follows a failed socket (the browser fires error first), so only close is wired
export interface Sock {
  send(s: string): void;
  close(): void;
  onopen: ((e: unknown) => void) | null;
  onmessage: ((e: { data: string }) => void) | null;
  onclose: ((e: { code: number }) => void) | null;
}

// the EventSource shape a stream falls back to
export interface Native {
  readonly readyState: number;
  onopen: ((e: unknown) => void) | null;
  onerror: ((e: unknown) => void) | null;
  addEventListener(name: string, fn: Listener): void;
  removeEventListener(name: string, fn: Listener): void;
  close(): void;
}

type Store = { getItem(k: string): string | null; setItem(k: string, v: string): void };

export type Env = {
  WS: new (url: string) => Sock;
  setTimeout: (f: () => void, ms: number) => unknown;
  clearTimeout: (t: unknown) => void;
  random: () => number;
  store: Store; // this tab: the reload stamp
  local: Store; // every tab: the fallback verdicts
  now: () => number;
  path: string;
  reload: () => void;
  bar: (show: boolean) => void;
  busy: () => boolean;
  native: (url: string) => Native;
  liveWs: () => boolean; // the page carries data-live-ws: sockets are on
  alive: () => Promise<boolean>; // does the panel answer (health check)
};

// the stream endings that ride the sockets; logs go on the logs socket
const WS_PATHS = ["/events", "/live", "/logs/stream"];
// a socket that heard nothing this long is dead (the server beats every 15 s of quiet)
const IDLE_MS = 40000;
// the panel has too many live sockets for this user: retry slowly, never fall back
const TOO_MANY = 4429;
const TOO_MANY_MS = 30000;
// a handshake still pending after this is given up
const CONNECT_MS = 10000;
// how long a fallback to EventSource is remembered
const NATIVE_MS = 3600000;
// a view closed with 500 this often in a row is over the server's frame limit
const MAX_500 = 5;

// the server's frames: any other JSON is a proxy talking, no sign that the socket works
const OPS = ["open", "event", "closed", "beat"];

type Frame = {
  op?: string;
  id?: number;
  kind?: string;
  event?: unknown;
  data?: unknown;
  last?: string;
  status?: number;
};

// 0.5 s doubling to 4 s, up to 25% shorter at random
function backoff(o: { wait: number }, env: Env): number {
  const ms = o.wait * (1 - 0.25 * env.random());
  o.wait = Math.min(o.wait * 2, 4000);
  return ms;
}

// true when this reason already reloaded the page within 60 s. Storage that
// throws counts as yes: the page shows the bar, never a loop.
function stamped(env: Env, key: string): boolean {
  try {
    const at = env.store.getItem(key);
    if (at !== null && env.now() - Number(at) < 60000) return true;
    env.store.setItem(key, String(env.now()));
    return false;
  } catch {
    return true;
  }
}

// when a remembered fallback ends; storage that throws means none, never an error
function remembered(env: Env, key: string): number {
  try {
    return Number(env.local.getItem(key));
  } catch {
    return 0;
  }
}

// a page's own callback that throws must not stop the others, nor the reconnect
function call<T>(fn: ((e: T) => void) | null, e: T): void {
  try {
    fn?.(e);
  } catch (err) {
    console.error(err);
  }
}

// Log views have their own socket, so a flood of lines never queues behind the page's state.
const LOGS_PATH = "/logs/stream";
const LINGER_MS = 5000;

// One per page: the sockets, the fallback state and the one reload or bar a page may ask for.
export class Live {
  env: Env;
  socketUrl: string;
  logsUrl: string;
  conn: Conn | null = null;
  logs: Conn | null = null;
  asked: string | null = null; // the path a reload or the bar was asked for: it asks nothing more of that sort
  native: number; // the ui socket gave up: new streams are real EventSources until then
  logsNative: number; // the logs socket gave up: new log views are real EventSources until then

  constructor(env: Env, socketUrl: string, logsUrl = socketUrl.replace("/-/live/ui", "/-/live/logs")) {
    this.env = env;
    this.socketUrl = socketUrl;
    this.logsUrl = logsUrl;
    this.native = remembered(env, "live-native");
    this.logsNative = remembered(env, "live-native-logs");
  }

  create(url: string): Native {
    const path = new URL(url, "http://local").pathname;
    const rides = this.env.liveWs() && WS_PATHS.some((p) => path.endsWith(p));
    const logs = path.endsWith(LOGS_PATH);
    const now = this.env.now();
    if (!rides || now < this.native || (logs && now < this.logsNative)) return this.env.native(url);
    const c = logs ? (this.logs ??= new Conn(this, this.logsUrl, true)) : (this.conn ??= new Conn(this, this.socketUrl));
    const s = new LiveSource(c, url);
    c.add(s);
    return s;
  }

  // barOnly: a new page would end up here again, so never a reload (and no stamp)
  askReload(barOnly = false): void {
    if (this.asked !== null && !barOnly) return;
    this.asked = this.env.path;
    if (barOnly || this.env.busy() || stamped(this.env, "live-reload:" + this.env.path)) this.env.bar(true);
    else this.env.reload();
  }

  // htmx may have gone to another page in this document: the old page's bar does not hold there
  moved(): void {
    if (this.asked === null || this.asked === this.env.path) return;
    this.asked = null;
    this.env.bar(false);
    if (this.conn?.stopped || this.logs?.stopped) this.askReload(); // nothing is live here either
  }

  // the page woke up or the network came back: an open socket checks how long it has been quiet
  check(): void {
    this.conn?.check();
    this.logs?.check();
  }

  // signed out: reload at once, busy or not, the server sends the login page
  login(): void {
    this.conn?.stop();
    this.logs?.stop();
    this.env.reload();
  }

  // five connects in a row ended without a frame: in place, the page keeps its state.
  // A stream made after the hour gets a fresh socket; the ones here stay native.
  fallback(conn: Conn): void {
    const until = this.env.now() + NATIVE_MS;
    if (conn.isLogs) [this.logsNative, this.logs] = [until, null];
    else [this.native, this.conn] = [until, null];
    try {
      this.env.local.setItem(conn.isLogs ? "live-native-logs" : "live-native", String(until));
    } catch {
      // not remembered
    }
    conn.toNative();
  }

  // bfcache restore: the socket is gone, connect at once
  resume(): void {
    this.conn?.resume();
    this.logs?.resume();
  }
}

export class Conn {
  live: Live;
  url: string;
  isLogs: boolean; // the logs socket: closes itself when its last view goes
  idle: unknown = null; // the linger timer of the logs socket
  sources: LiveSource[] = [];
  route = new Map<number, LiveSource>(); // current subscription id to its stream
  nextId = 1;
  gen = 0;
  sock: Sock | null = null;
  open = false;
  stopped = false;
  fails = 0;
  wait = 500;
  heard = false; // a valid frame came on this connection: the socket works
  lastHeard = 0; // the last valid frame, or the start of the connect
  probing = false; // a panel check is out
  yes = false; // a panel check said yes: one more failed connect must say it again
  timer: unknown = null;
  watch: unknown = null; // the deadline of the handshake, then the idle check

  constructor(live: Live, url: string, isLogs = false) {
    this.live = live;
    this.url = url;
    this.isLogs = isLogs;
  }

  add(s: LiveSource): void {
    this.clearIdle();
    if (this.stopped) {
      // made after the socket gave up: one error, once the caller has the object, and no retry
      s.done = true;
      this.live.env.setTimeout(() => {
        if (s.readyState === 0) s.fail();
      }, 0);
      return;
    }
    this.sources.push(s);
    if (this.open) s.subscribe();
    else if (!this.sock && this.timer === null) this.connect();
  }

  connect(): void {
    this.timer = null;
    if (this.sock) return; // an onerror handler made a stream and connected already
    this.heard = false;
    const g = ++this.gen;
    const s = new this.live.env.WS(this.url);
    this.sock = s;
    s.onopen = () => {
      if (this.current(g)) this.onOpen();
    };
    s.onmessage = (e) => {
      if (this.current(g)) this.onMessage(e.data);
    };
    s.onclose = (e) => this.lost(g, e.code);
    this.lastHeard = this.live.env.now();
    this.arm(CONNECT_MS);
  }

  current(g: number): boolean {
    return g === this.gen && this.sock !== null;
  }

  onOpen(): void {
    this.open = true;
    this.lastHeard = this.live.env.now();
    this.arm(IDLE_MS);
    for (const s of this.sources.slice()) if (!s.done) s.subscribe();
  }

  forgetSource(s: LiveSource): void {
    this.sources = this.sources.filter((x) => x !== s);
    if (this.isLogs && !this.stopped && this.sources.length === 0) this.linger();
  }

  onMessage(raw: string): void {
    let f: Frame;
    try {
      f = JSON.parse(raw);
    } catch {
      return;
    }
    if (!OPS.includes(f?.op ?? "")) return;
    this.lastHeard = this.live.env.now();
    // a proxy can accept and drop at once: only the server speaking makes a connect count as working
    if (!this.heard) {
      this.heard = true;
      this.wait = 500;
      this.fails = 0;
      this.yes = false;
    }
    const s = typeof f.id === "number" ? this.route.get(f.id) : undefined;
    if (!s) return;
    if (f.op === "open") s.opened();
    else if (f.op === "event") s.event(f);
    else if (f.op === "closed") s.closed(typeof f.status === "number" ? f.status : 0);
  }

  lost(g: number, code: number): void {
    if (!this.current(g)) return;
    // read before the callbacks: one may connect again. A refused socket is no failed
    // connect: the panel is up, so it never falls back
    const busy = code === TOO_MANY;
    const failed = !this.heard && !busy;
    this.sock = null;
    this.open = false;
    this.unwatch();
    if (code === 4401) return this.live.login();
    if (code === 1008 || code === 4400) {
      this.stop();
      return this.live.askReload();
    }
    if (failed) this.fails++;
    for (const s of this.sources.slice()) s.lostSocket();
    if (failed && this.fails >= 5 && !this.probing) this.probe();
    if (!this.sources.some((s) => !s.done)) return; // nothing left to carry: the next add connects
    this.timer = this.live.env.setTimeout(() => this.connect(), busy ? TOO_MANY_MS : backoff(this, this.live.env));
  }

  // a handshake past CONNECT_MS or an open socket quiet for IDLE_MS is dead: the close path,
  // and an open one gets its fresh socket now
  watchdog(): void {
    this.unwatch();
    if (!this.sock) return;
    const wasOpen = this.open;
    const left = (wasOpen ? IDLE_MS : CONNECT_MS) - (this.live.env.now() - this.lastHeard);
    if (left > 0) return this.arm(left);
    this.sock.close();
    this.lost(this.gen, 0);
    if (wasOpen && this.timer !== null) {
      this.clear();
      this.connect();
    }
  }

  check(): void {
    if (this.sock) this.watchdog();
  }

  arm(ms: number): void {
    this.unwatch();
    this.watch = this.live.env.setTimeout(() => {
      this.watch = null;
      this.watchdog();
    }, ms);
  }

  unwatch(): void {
    if (this.watch !== null) this.live.env.clearTimeout(this.watch);
    this.watch = null;
  }

  // Five failures in a row: does the panel answer? Two yeses with a failed connect between
  // mean the socket is the problem (fallback). No, or no answer, means the panel is down: keep
  // retrying, ask at the next failure. An answer counts until a socket works or the conn stops.
  probe(): void {
    this.probing = true;
    const answer = (ok: boolean) => {
      this.probing = false;
      if (this.stopped || this.fails < 5) return; // under 5: a socket worked since the check began
      // a yes only proves the sockets are blocked when a connect fails after it
      if (!ok) this.yes = false;
      else if (this.yes) this.live.fallback(this);
      else this.yes = true;
    };
    this.live.env.alive().then(answer, () => answer(false));
  }

  send(m: object): void {
    if (this.open && this.sock) this.sock.send(JSON.stringify(m));
  }

  clear(): void {
    if (this.timer !== null) this.live.env.clearTimeout(this.timer);
    this.timer = null;
  }

  clearIdle(): void {
    if (this.idle !== null) this.live.env.clearTimeout(this.idle);
    this.idle = null;
  }

  // no view left: close after a while, so a view opened again soon reuses the socket
  linger(): void {
    this.clearIdle();
    this.idle = this.live.env.setTimeout(() => this.park(), LINGER_MS);
  }

  // close with a normal close; nothing hears an error and nothing reconnects
  park(): void {
    this.clear();
    this.clearIdle();
    this.unwatch();
    const s = this.sock;
    this.sock = null;
    this.open = false;
    if (s) s.close();
  }

  // give up the socket; the streams stay as they are
  shut(): void {
    this.stopped = true;
    this.park();
  }

  stop(): void {
    if (this.stopped) return;
    this.shut();
    for (const s of this.sources.slice()) s.halt();
  }

  toNative(): void {
    this.shut();
    for (const s of this.sources.slice()) if (!s.done) s.toNative();
  }

  resume(): void {
    if (this.stopped || !this.sources.some((s) => !s.done)) return;
    const had = this.sock !== null;
    this.park();
    if (had) for (const src of this.sources.slice()) src.lostSocket();
    this.connect();
  }
}

export class LiveSource {
  readonly url: string;
  onopen: ((e: unknown) => void) | null = null;
  onerror: ((e: unknown) => void) | null = null;
  conn: Conn;
  state = 0;
  id = 0; // the subscription in flight on the socket, 0 for none
  last: string | undefined = undefined;
  wasOpen = false;
  done = false; // no more retries on this page
  wait = 500;
  tooBig = 0; // closes with 500 in a row
  timer: unknown = null;
  healthy: unknown = null;
  inner: Native | null = null;
  listeners = new Map<string, Listener[]>();

  constructor(conn: Conn, url: string) {
    this.conn = conn;
    this.url = url;
  }

  get readyState(): number {
    return this.inner ? this.inner.readyState : this.state;
  }

  addEventListener(name: string, fn: Listener): void {
    this.listeners.set(name, [...(this.listeners.get(name) ?? []), fn]);
    if (this.inner) this.inner.addEventListener(name, fn);
  }

  removeEventListener(name: string, fn: Listener): void {
    this.listeners.set(name, (this.listeners.get(name) ?? []).filter((f) => f !== fn));
    if (this.inner) this.inner.removeEventListener(name, fn);
  }

  close(): void {
    if (this.inner) return this.inner.close();
    this.done = true;
    this.cancel();
    this.unsubscribe();
    this.state = 2;
    this.conn.forgetSource(this);
  }

  subscribe(): void {
    this.cancel();
    const c = this.conn;
    if (this.id !== 0 || this.done || this.inner || !c.open) return;
    this.id = c.nextId++;
    c.route.set(this.id, this);
    const m: { op: string; id: number; url: string; last?: string } = { op: "sub", id: this.id, url: this.url };
    if (this.last !== undefined) m.last = this.last;
    c.send(m);
  }

  forget(): void {
    if (this.id === 0) return;
    this.conn.route.delete(this.id);
    this.id = 0;
  }

  unsubscribe(): void {
    if (this.id !== 0) this.conn.send({ op: "unsub", id: this.id });
    this.forget();
  }

  cancel(): void {
    const env = this.conn.live.env;
    if (this.timer !== null) env.clearTimeout(this.timer);
    if (this.healthy !== null) env.clearTimeout(this.healthy);
    this.timer = null;
    this.healthy = null;
  }

  schedule(ms: number): void {
    this.cancel();
    this.timer = this.conn.live.env.setTimeout(() => {
      this.timer = null;
      this.subscribe();
    }, ms);
  }

  fail(): void {
    this.state = 0;
    call(this.onerror, { type: "error" });
  }

  // a stream that is finished on this page: no retry, state 0
  halt(): void {
    if (this.done) return; // closed or already halted: no second onerror, state stays 2
    this.done = true;
    this.cancel();
    this.forget();
    this.conn.forgetSource(this);
    this.fail();
  }

  lostSocket(): void {
    if (this.done) return;
    this.cancel();
    this.forget();
    this.fail();
  }

  opened(): void {
    this.cancel();
    this.state = 1;
    this.wasOpen = true;
    const env = this.conn.live.env;
    this.healthy = env.setTimeout(() => {
      this.healthy = null;
      this.wait = 500;
      this.tooBig = 0;
    }, 1000);
    call(this.onopen, { type: "open" });
  }

  event(f: Frame): void {
    const fns = this.listeners.get(f.event as string) ?? [];
    if (fns.length === 0) return; // not shown here, so a reconnect must not skip it
    // the pane empties: the old cursor says nothing about it any more
    if (f.event === "reset") this.last = undefined;
    if (typeof f.last === "string") this.last = f.last;
    // an event without its own id carries the last one seen, as an EventSource does
    const e = { type: f.event as string, data: f.data as string, lastEventId: this.last ?? "" };
    for (const fn of fns) call(fn, e);
  }

  closed(status: number): void {
    this.forget();
    this.cancel();
    if (status === 401) return this.conn.live.login();
    this.tooBig = status === 500 ? this.tooBig + 1 : 0;
    if (this.tooBig >= MAX_500) {
      this.halt();
      return this.conn.live.askReload(true);
    }
    if (status === 403 || status === 404 || (status >= 200 && status < 400)) {
      if (this.wasOpen) {
        this.halt();
        return this.conn.live.askReload();
      }
      this.fail();
      return this.schedule(30000);
    }
    this.fail();
    this.schedule(backoff(this, this.conn.live.env));
  }

  toNative(): void {
    this.cancel();
    this.forget();
    const n = this.conn.live.env.native(this.url);
    this.inner = n;
    n.onopen = (e) => this.onopen?.(e);
    n.onerror = (e) => this.onerror?.(e);
    for (const [name, fns] of this.listeners) for (const fn of fns) n.addEventListener(name, fn);
    this.conn.forgetSource(this);
  }
}

// Bootstrap: only in a page with htmx. main.js wraps whatever is set here, so
// this file must load before it.
declare const htmx: { createEventSource?: (url: string) => unknown } | undefined;
type Win = Window & { pollDirty?: (root: Element) => boolean };
const HEALTH_URL = "/api/health"; // the panel's health route: the one place it is named

if (typeof document !== "undefined" && typeof htmx !== "undefined" && htmx) {
  const env: Env = {
    WS: WebSocket as unknown as new (url: string) => Sock,
    setTimeout: (f, ms) => setTimeout(f, ms),
    clearTimeout: (t) => clearTimeout(t as number),
    random: () => Math.random(),
    store: {
      getItem: (k) => sessionStorage.getItem(k),
      setItem: (k, v) => sessionStorage.setItem(k, v),
    },
    local: {
      getItem: (k) => localStorage.getItem(k),
      setItem: (k, v) => localStorage.setItem(k, v),
    },
    now: () => Date.now(),
    // read when asked: htmx navigation moves the page to another path
    get path() {
      return location.pathname;
    },
    reload: () => location.reload(),
    bar: (show) => {
      const b = document.getElementById("stale-page");
      if (b) b.hidden = !show;
    },
    busy: () => !!document.querySelector("term-pane") || !!(window as Win).pollDirty?.(document.body),
    native: (url) => new EventSource(url, { withCredentials: true }) as unknown as Native,
    liveWs: () => document.body?.hasAttribute("data-live-ws") ?? false,
    // async: a throw here is a "no", never an exception inside lost()
    alive: async () => (await fetch(HEALTH_URL, { cache: "no-store", signal: AbortSignal.timeout(CONNECT_MS) })).ok,
  };
  const proto = location.protocol === "https:" ? "wss:" : "ws:";
  const live = new Live(env, `${proto}//${location.host}/-/live/ui?v=1`);
  htmx.createEventSource = (url) => live.create(url);
  for (const e of ["htmx:afterSettle", "htmx:historyRestore"]) document.addEventListener(e, () => live.moved());
  // a sleeping laptop or a changed network leaves a dead socket that only the idle check finds
  window.addEventListener("online", () => live.check());
  document.addEventListener("visibilitychange", () => {
    if (!document.hidden) live.check();
  });
  window.addEventListener("pageshow", (e) => {
    if (e.persisted) live.resume();
  });
}
