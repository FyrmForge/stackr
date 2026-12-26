function exitFrame(data) {
    try {
        const m = JSON.parse(data);
        return m?.type === "exit" && typeof m.code === "number" ? m : null;
    }
    catch {
        return null;
    }
}
class TermPane extends HTMLElement {
    ws = null;
    term = null;
    watch = null;
    exit = null;
    words = new Map();
    ticketed = false;
    ticket = null;
    dialed = false;
    loadTicks = 0;
    failed = false;
    retry;
    connectedCallback() {
        if (this.failed)
            return;
        this.words = new Map(Object.entries(JSON.parse(this.getAttribute("words") ?? "{}")));
        const t = this.getAttribute("ticket");
        if (t !== null) {
            this.ticketed = true;
            this.ticket = t;
            this.removeAttribute("ticket");
        }
        if (this.ticketed && this.dialed)
            return;
        if (typeof Terminal === "undefined" || typeof FitAddon === "undefined") {
            if (this.ticketed && ++this.loadTicks > 400) {
                this.failed = true;
                this.ticket = null;
                this.style.color = "#ffffff";
                this.setAttribute("role", "alert");
                this.textContent = "The terminal could not load. Reload the page.";
                return;
            }
            this.retry = setTimeout(() => {
                this.retry = undefined;
                if (this.isConnected && !this.term)
                    this.connectedCallback();
            }, 50);
            return;
        }
        const ticket = this.ticket;
        this.ticket = null;
        const term = new Terminal({ fontSize: 14, cursorBlink: !this.ticketed, theme: { background: "#000000" } });
        const fit = new FitAddon.FitAddon();
        term.loadAddon(fit);
        term.open(this);
        this.term = term;
        fit.fit();
        if (this.ticketed)
            term.write("Opening shell");
        if (this.ticketed)
            term.focus();
        const url = new URL(this.getAttribute("url") ?? "", location.href);
        url.protocol = location.protocol === "https:" ? "wss:" : "ws:";
        const ws = new WebSocket(url);
        ws.binaryType = "arraybuffer";
        this.ws = ws;
        this.dialed = true;
        const resize = (cols, rows) => {
            if (ws.readyState === WebSocket.OPEN)
                ws.send(JSON.stringify({ type: "resize", cols, rows }));
        };
        let live = false;
        ws.onopen = () => {
            if (ticket !== null)
                ws.send(JSON.stringify({ type: "open", ticket }));
            resize(term.cols, term.rows);
        };
        ws.onmessage = (e) => {
            if (typeof e.data === "string") {
                this.exit = exitFrame(e.data) ?? this.exit;
                return;
            }
            if (!live && this.ticketed)
                term.write("\x1b[2J\x1b[H");
            live = true;
            term.write(new Uint8Array(e.data));
        };
        ws.onclose = (e) => {
            const x = this.exit;
            const why = x ? ` (exit ${x.code})` : e.reason ? ` ${e.reason}` : "";
            const word = x?.reason
                ? (this.ticketed && this.words.get(x.reason)) || `[closed: ${x.reason}]`
                : x?.code === 0 ? "[closed]" : this.ticketed && x ? `[closed: exit ${x.code}]` : null;
            if (this.ticketed && !live && !x)
                term.write("\r\n[could not connect]\r\n");
            else
                term.write(`\r\n${word ?? `[disconnected]${why}`}\r\n`);
            const asking = this.closest("#node-shell")?.querySelector("dialog[open]");
            if (!this.ticketed || x?.reason === "revoked")
                return;
            const send = () => this.dispatchEvent(new CustomEvent("term-closed", { bubbles: true }));
            if (asking)
                asking.addEventListener("close", send, { once: true });
            else
                send();
        };
        term.onData((d) => {
            if (ws.readyState !== WebSocket.OPEN)
                return;
            const b = new TextEncoder().encode(d);
            for (let i = 0; i < b.length; i += 32768)
                ws.send(b.subarray(i, i + 32768));
        });
        term.onResize((s) => resize(s.cols, s.rows));
        this.watch = new ResizeObserver(() => fit.fit());
        this.watch.observe(this);
    }
    disconnectedCallback() {
        clearTimeout(this.retry);
        this.retry = undefined;
        this.watch?.disconnect();
        this.watch = null;
        if (this.ws)
            this.ws.onclose = null;
        this.ws?.close();
        this.ws = null;
        this.term?.dispose();
        this.term = null;
    }
}
customElements.define("term-pane", TermPane);
export {};
