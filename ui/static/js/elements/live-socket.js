const WS_PATHS = ["/events", "/live", "/logs/stream"];
const IDLE_MS = 40000;
const TOO_MANY = 4429;
const TOO_MANY_MS = 30000;
const CONNECT_MS = 10000;
const NATIVE_MS = 3600000;
const MAX_500 = 5;
const OPS = ["open", "event", "closed", "beat"];
function backoff(o, env) {
    const ms = o.wait * (1 - 0.25 * env.random());
    o.wait = Math.min(o.wait * 2, 4000);
    return ms;
}
function stamped(env, key) {
    try {
        const at = env.store.getItem(key);
        if (at !== null && env.now() - Number(at) < 60000)
            return true;
        env.store.setItem(key, String(env.now()));
        return false;
    }
    catch {
        return true;
    }
}
function remembered(env, key) {
    try {
        return Number(env.local.getItem(key));
    }
    catch {
        return 0;
    }
}
function call(fn, e) {
    try {
        fn?.(e);
    }
    catch (err) {
        console.error(err);
    }
}
const LOGS_PATH = "/logs/stream";
const LINGER_MS = 5000;
export class Live {
    env;
    socketUrl;
    logsUrl;
    conn = null;
    logs = null;
    asked = null;
    native;
    logsNative;
    constructor(env, socketUrl, logsUrl = socketUrl.replace("/-/live/ui", "/-/live/logs")) {
        this.env = env;
        this.socketUrl = socketUrl;
        this.logsUrl = logsUrl;
        this.native = remembered(env, "live-native");
        this.logsNative = remembered(env, "live-native-logs");
    }
    create(url) {
        const path = new URL(url, "http://local").pathname;
        const rides = this.env.liveWs() && WS_PATHS.some((p) => path.endsWith(p));
        const logs = path.endsWith(LOGS_PATH);
        const now = this.env.now();
        if (!rides || now < this.native || (logs && now < this.logsNative))
            return this.env.native(url);
        const c = logs ? (this.logs ??= new Conn(this, this.logsUrl, true)) : (this.conn ??= new Conn(this, this.socketUrl));
        const s = new LiveSource(c, url);
        c.add(s);
        return s;
    }
    askReload(barOnly = false) {
        if (this.asked !== null && !barOnly)
            return;
        this.asked = this.env.path;
        if (barOnly || this.env.busy() || stamped(this.env, "live-reload:" + this.env.path))
            this.env.bar(true);
        else
            this.env.reload();
    }
    moved() {
        if (this.asked === null || this.asked === this.env.path)
            return;
        this.asked = null;
        this.env.bar(false);
        if (this.conn?.stopped || this.logs?.stopped)
            this.askReload();
    }
    check() {
        this.conn?.check();
        this.logs?.check();
    }
    login() {
        this.conn?.stop();
        this.logs?.stop();
        this.env.reload();
    }
    fallback(conn) {
        const until = this.env.now() + NATIVE_MS;
        if (conn.isLogs)
            [this.logsNative, this.logs] = [until, null];
        else
            [this.native, this.conn] = [until, null];
        try {
            this.env.local.setItem(conn.isLogs ? "live-native-logs" : "live-native", String(until));
        }
        catch {
        }
        conn.toNative();
    }
    resume() {
        this.conn?.resume();
        this.logs?.resume();
    }
}
export class Conn {
    live;
    url;
    isLogs;
    idle = null;
    sources = [];
    route = new Map();
    nextId = 1;
    gen = 0;
    sock = null;
    open = false;
    stopped = false;
    fails = 0;
    wait = 500;
    heard = false;
    lastHeard = 0;
    probing = false;
    yes = false;
    timer = null;
    watch = null;
    constructor(live, url, isLogs = false) {
        this.live = live;
        this.url = url;
        this.isLogs = isLogs;
    }
    add(s) {
        this.clearIdle();
        if (this.stopped) {
            s.done = true;
            this.live.env.setTimeout(() => {
                if (s.readyState === 0)
                    s.fail();
            }, 0);
            return;
        }
        this.sources.push(s);
        if (this.open)
            s.subscribe();
        else if (!this.sock && this.timer === null)
            this.connect();
    }
    connect() {
        this.timer = null;
        if (this.sock)
            return;
        this.heard = false;
        const g = ++this.gen;
        const s = new this.live.env.WS(this.url);
        this.sock = s;
        s.onopen = () => {
            if (this.current(g))
                this.onOpen();
        };
        s.onmessage = (e) => {
            if (this.current(g))
                this.onMessage(e.data);
        };
        s.onclose = (e) => this.lost(g, e.code);
        this.lastHeard = this.live.env.now();
        this.arm(CONNECT_MS);
    }
    current(g) {
        return g === this.gen && this.sock !== null;
    }
    onOpen() {
        this.open = true;
        this.lastHeard = this.live.env.now();
        this.arm(IDLE_MS);
        for (const s of this.sources.slice())
            if (!s.done)
                s.subscribe();
    }
    forgetSource(s) {
        this.sources = this.sources.filter((x) => x !== s);
        if (this.isLogs && !this.stopped && this.sources.length === 0)
            this.linger();
    }
    onMessage(raw) {
        let f;
        try {
            f = JSON.parse(raw);
        }
        catch {
            return;
        }
        if (!OPS.includes(f?.op ?? ""))
            return;
        this.lastHeard = this.live.env.now();
        if (!this.heard) {
            this.heard = true;
            this.wait = 500;
            this.fails = 0;
            this.yes = false;
        }
        const s = typeof f.id === "number" ? this.route.get(f.id) : undefined;
        if (!s)
            return;
        if (f.op === "open")
            s.opened();
        else if (f.op === "event")
            s.event(f);
        else if (f.op === "closed")
            s.closed(typeof f.status === "number" ? f.status : 0);
    }
    lost(g, code) {
        if (!this.current(g))
            return;
        const busy = code === TOO_MANY;
        const failed = !this.heard && !busy;
        this.sock = null;
        this.open = false;
        this.unwatch();
        if (code === 4401)
            return this.live.login();
        if (code === 1008 || code === 4400) {
            this.stop();
            return this.live.askReload();
        }
        if (failed)
            this.fails++;
        for (const s of this.sources.slice())
            s.lostSocket();
        if (failed && this.fails >= 5 && !this.probing)
            this.probe();
        if (!this.sources.some((s) => !s.done))
            return;
        this.timer = this.live.env.setTimeout(() => this.connect(), busy ? TOO_MANY_MS : backoff(this, this.live.env));
    }
    watchdog() {
        this.unwatch();
        if (!this.sock)
            return;
        const wasOpen = this.open;
        const left = (wasOpen ? IDLE_MS : CONNECT_MS) - (this.live.env.now() - this.lastHeard);
        if (left > 0)
            return this.arm(left);
        this.sock.close();
        this.lost(this.gen, 0);
        if (wasOpen && this.timer !== null) {
            this.clear();
            this.connect();
        }
    }
    check() {
        if (this.sock)
            this.watchdog();
    }
    arm(ms) {
        this.unwatch();
        this.watch = this.live.env.setTimeout(() => {
            this.watch = null;
            this.watchdog();
        }, ms);
    }
    unwatch() {
        if (this.watch !== null)
            this.live.env.clearTimeout(this.watch);
        this.watch = null;
    }
    probe() {
        this.probing = true;
        const answer = (ok) => {
            this.probing = false;
            if (this.stopped || this.fails < 5)
                return;
            if (!ok)
                this.yes = false;
            else if (this.yes)
                this.live.fallback(this);
            else
                this.yes = true;
        };
        this.live.env.alive().then(answer, () => answer(false));
    }
    send(m) {
        if (this.open && this.sock)
            this.sock.send(JSON.stringify(m));
    }
    clear() {
        if (this.timer !== null)
            this.live.env.clearTimeout(this.timer);
        this.timer = null;
    }
    clearIdle() {
        if (this.idle !== null)
            this.live.env.clearTimeout(this.idle);
        this.idle = null;
    }
    linger() {
        this.clearIdle();
        this.idle = this.live.env.setTimeout(() => this.park(), LINGER_MS);
    }
    park() {
        this.clear();
        this.clearIdle();
        this.unwatch();
        const s = this.sock;
        this.sock = null;
        this.open = false;
        if (s)
            s.close();
    }
    shut() {
        this.stopped = true;
        this.park();
    }
    stop() {
        if (this.stopped)
            return;
        this.shut();
        for (const s of this.sources.slice())
            s.halt();
    }
    toNative() {
        this.shut();
        for (const s of this.sources.slice())
            if (!s.done)
                s.toNative();
    }
    resume() {
        if (this.stopped || !this.sources.some((s) => !s.done))
            return;
        const had = this.sock !== null;
        this.park();
        if (had)
            for (const src of this.sources.slice())
                src.lostSocket();
        this.connect();
    }
}
export class LiveSource {
    url;
    onopen = null;
    onerror = null;
    conn;
    state = 0;
    id = 0;
    last = undefined;
    wasOpen = false;
    done = false;
    wait = 500;
    tooBig = 0;
    timer = null;
    healthy = null;
    inner = null;
    listeners = new Map();
    constructor(conn, url) {
        this.conn = conn;
        this.url = url;
    }
    get readyState() {
        return this.inner ? this.inner.readyState : this.state;
    }
    addEventListener(name, fn) {
        this.listeners.set(name, [...(this.listeners.get(name) ?? []), fn]);
        if (this.inner)
            this.inner.addEventListener(name, fn);
    }
    removeEventListener(name, fn) {
        this.listeners.set(name, (this.listeners.get(name) ?? []).filter((f) => f !== fn));
        if (this.inner)
            this.inner.removeEventListener(name, fn);
    }
    close() {
        if (this.inner)
            return this.inner.close();
        this.done = true;
        this.cancel();
        this.unsubscribe();
        this.state = 2;
        this.conn.forgetSource(this);
    }
    subscribe() {
        this.cancel();
        const c = this.conn;
        if (this.id !== 0 || this.done || this.inner || !c.open)
            return;
        this.id = c.nextId++;
        c.route.set(this.id, this);
        const m = { op: "sub", id: this.id, url: this.url };
        if (this.last !== undefined)
            m.last = this.last;
        c.send(m);
    }
    forget() {
        if (this.id === 0)
            return;
        this.conn.route.delete(this.id);
        this.id = 0;
    }
    unsubscribe() {
        if (this.id !== 0)
            this.conn.send({ op: "unsub", id: this.id });
        this.forget();
    }
    cancel() {
        const env = this.conn.live.env;
        if (this.timer !== null)
            env.clearTimeout(this.timer);
        if (this.healthy !== null)
            env.clearTimeout(this.healthy);
        this.timer = null;
        this.healthy = null;
    }
    schedule(ms) {
        this.cancel();
        this.timer = this.conn.live.env.setTimeout(() => {
            this.timer = null;
            this.subscribe();
        }, ms);
    }
    fail() {
        this.state = 0;
        call(this.onerror, { type: "error" });
    }
    halt() {
        if (this.done)
            return;
        this.done = true;
        this.cancel();
        this.forget();
        this.conn.forgetSource(this);
        this.fail();
    }
    lostSocket() {
        if (this.done)
            return;
        this.cancel();
        this.forget();
        this.fail();
    }
    opened() {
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
    event(f) {
        const fns = this.listeners.get(f.event) ?? [];
        if (fns.length === 0)
            return;
        if (f.event === "reset")
            this.last = undefined;
        if (typeof f.last === "string")
            this.last = f.last;
        const e = { type: f.event, data: f.data, lastEventId: this.last ?? "" };
        for (const fn of fns)
            call(fn, e);
    }
    closed(status) {
        this.forget();
        this.cancel();
        if (status === 401)
            return this.conn.live.login();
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
    toNative() {
        this.cancel();
        this.forget();
        const n = this.conn.live.env.native(this.url);
        this.inner = n;
        n.onopen = (e) => this.onopen?.(e);
        n.onerror = (e) => this.onerror?.(e);
        for (const [name, fns] of this.listeners)
            for (const fn of fns)
                n.addEventListener(name, fn);
        this.conn.forgetSource(this);
    }
}
const HEALTH_URL = "/api/health";
if (typeof document !== "undefined" && typeof htmx !== "undefined" && htmx) {
    const env = {
        WS: WebSocket,
        setTimeout: (f, ms) => setTimeout(f, ms),
        clearTimeout: (t) => clearTimeout(t),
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
        get path() {
            return location.pathname;
        },
        reload: () => location.reload(),
        bar: (show) => {
            const b = document.getElementById("stale-page");
            if (b)
                b.hidden = !show;
        },
        busy: () => !!document.querySelector("term-pane") || !!window.pollDirty?.(document.body),
        native: (url) => new EventSource(url, { withCredentials: true }),
        liveWs: () => document.body?.hasAttribute("data-live-ws") ?? false,
        alive: async () => (await fetch(HEALTH_URL, { cache: "no-store", signal: AbortSignal.timeout(CONNECT_MS) })).ok,
    };
    const proto = location.protocol === "https:" ? "wss:" : "ws:";
    const live = new Live(env, `${proto}//${location.host}/-/live/ui?v=1`);
    htmx.createEventSource = (url) => live.create(url);
    for (const e of ["htmx:afterSettle", "htmx:historyRestore"])
        document.addEventListener(e, () => live.moved());
    window.addEventListener("online", () => live.check());
    document.addEventListener("visibilitychange", () => {
        if (!document.hidden)
            live.check();
    });
    window.addEventListener("pageshow", (e) => {
        if (e.persisted)
            live.resume();
    });
}
