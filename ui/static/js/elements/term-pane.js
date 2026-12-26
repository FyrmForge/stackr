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
        this.exit = null;
        term.loadAddon(fit);
        term.open(this);
        this.term = term;
        fit.fit();
        if (this.ticketed)
            term.write("Opening shell");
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
            if (this.ticketed)
                term.focus();
        };
        ws.onmessage = (e) => {
            if (typeof e.data === "string") {
                const m = JSON.parse(e.data);
                if (m.type === "exit")
                    this.exit = m;
                if (m.type === "ready" && size > 1 << 20)
                    term.write("\r\n[paste too big, nothing was sent]\r\n");
                if (m.type === "ready")
                    held = held?.forEach(send) ?? null;
                return;
            }
            if (!live && this.ticketed)
                term.write("\x1b[2J\x1b[H");
            live = true;
            term.write(new Uint8Array(e.data));
        };
        ws.onclose = (e) => {
            const x = this.exit;
            let word = `[disconnected]${e.reason ? ` ${e.reason}` : ""}`;
            if (x?.reason)
                word = (this.ticketed && this.words.get(x.reason)) || `[closed: ${x.reason}]`;
            else if (x)
                word = x.code ? `[closed: exit ${x.code}]` : "[closed]";
            else if (this.ticketed && !live)
                word = "[could not connect]";
            term.write(`\r\n${word}\r\n`);
            const asking = this.closest("#node-shell")?.querySelector("dialog[open]");
            if (!this.ticketed || x?.reason === "revoked")
                return;
            const tell = () => this.dispatchEvent(new CustomEvent("term-closed", { bubbles: true }));
            if (asking)
                asking.addEventListener("close", tell, { once: true });
            else
                tell();
        };
        let held = [];
        let size = 0;
        const send = (b) => {
            if (ws.readyState !== WebSocket.OPEN)
                return;
            for (let i = 0; i < b.length; i += 32768)
                ws.send(b.subarray(i, i + 32768));
        };
        term.onData((d) => {
            const b = new TextEncoder().encode(d);
            if (!held)
                return send(b);
            size += b.length;
            if (size > 1 << 20)
                held.length = 0;
            else
                held.push(b);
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
            this.ws.onclose = this.ws.onmessage = null;
        this.ws?.close();
        this.ws = null;
        this.term?.dispose();
        this.term = null;
    }
}
customElements.define("term-pane", TermPane);
export {};
