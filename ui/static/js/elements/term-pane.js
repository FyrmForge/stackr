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
    connectedCallback() {
        if (typeof Terminal === "undefined" || typeof FitAddon === "undefined") {
            setTimeout(() => this.isConnected && !this.term && this.connectedCallback(), 50);
            return;
        }
        const term = new Terminal({ fontSize: 14, cursorBlink: true, theme: { background: "#000000" } });
        const fit = new FitAddon.FitAddon();
        this.exit = null;
        term.loadAddon(fit);
        term.open(this);
        this.term = term;
        fit.fit();
        const url = new URL(this.getAttribute("url") ?? "", location.href);
        url.protocol = location.protocol === "https:" ? "wss:" : "ws:";
        const ws = new WebSocket(url);
        ws.binaryType = "arraybuffer";
        this.ws = ws;
        const resize = (cols, rows) => {
            if (ws.readyState === WebSocket.OPEN)
                ws.send(JSON.stringify({ type: "resize", cols, rows }));
        };
        ws.onopen = () => resize(term.cols, term.rows);
        ws.onmessage = (e) => {
            if (typeof e.data === "string") {
                if (e.data === '{"type":"ready"}')
                    flush();
                else
                    this.exit = exitFrame(e.data) ?? this.exit;
                return;
            }
            term.write(new Uint8Array(e.data));
        };
        ws.onclose = (e) => {
            const x = this.exit;
            const why = x ? ` (exit ${x.code})` : e.reason ? ` ${e.reason}` : "";
            term.write(x?.reason ? `\r\n[closed: ${x.reason}]\r\n` : `\r\n[disconnected]${why}\r\n`);
        };
        let held = [];
        let size = 0;
        const send = (b) => {
            if (ws.readyState !== WebSocket.OPEN)
                return;
            for (let i = 0; i < b.length; i += 32768)
                ws.send(b.subarray(i, i + 32768));
        };
        const flush = () => {
            if (held && size > 1 << 20)
                term.write("\r\n[paste too big, nothing was sent]\r\n");
            held?.forEach(send);
            held = null;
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
