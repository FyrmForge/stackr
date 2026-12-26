// <term-pane url="/api/v1/.../terminal?container=id"> is a shell in the
// browser: xterm.js over one websocket to the terminal endpoint. Binary
// frames are bytes both ways; text frames are JSON, resize out and exit in.
// xterm and its fit addon are vendored classic scripts the page loads first
// (they are globals); the session cookie authenticates the socket.
type Term = {
  cols: number;
  rows: number;
  open(el: HTMLElement): void;
  write(data: string | Uint8Array): void;
  loadAddon(a: unknown): void;
  onData(f: (d: string) => void): void;
  onResize(f: (s: { cols: number; rows: number }) => void): void;
  dispose(): void;
};
declare const Terminal: new (opts: object) => Term;
declare const FitAddon: { FitAddon: new () => { fit(): void } };

// the exit frame in a text frame, null for anything else
function exitFrame(data: string): { code: number; reason?: string } | null {
  try {
    const m = JSON.parse(data);
    return m?.type === "exit" && typeof m.code === "number" ? m : null;
  } catch {
    return null;
  }
}

class TermPane extends HTMLElement {
  private ws: WebSocket | null = null;
  private term: Term | null = null;
  private watch: ResizeObserver | null = null;
  private exit: { code: number; reason?: string } | null = null;

  connectedCallback(): void {
    // htmx injects the classic scripts async: wait until xterm has loaded.
    if (typeof Terminal === "undefined" || typeof FitAddon === "undefined") {
      setTimeout(() => this.isConnected && !this.term && this.connectedCallback(), 50);
      return;
    }
    // Literal black on purpose: a terminal is black in both themes, and the
    // output assumes a dark background.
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
    const resize = (cols: number, rows: number): void => {
      if (ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify({ type: "resize", cols, rows }));
    };
    ws.onopen = () => resize(term.cols, term.rows);
    ws.onmessage = (e) => {
      if (typeof e.data === "string") {
        if (e.data === '{"type":"ready"}') flush();
        else this.exit = exitFrame(e.data) ?? this.exit;
        return;
      }
      term.write(new Uint8Array(e.data as ArrayBuffer));
    };
    ws.onclose = (e) => {
      const x = this.exit;
      const why = x ? ` (exit ${x.code})` : e.reason ? ` ${e.reason}` : "";
      term.write(x?.reason ? `\r\n[closed: ${x.reason}]\r\n` : `\r\n[disconnected]${why}\r\n`);
    };
    // Keys and pastes wait for the ready frame: sent sooner they are lost, and
    // a paste across the opening would run only its tail. Past 1 MiB all of it
    // goes, never a part.
    let held: Uint8Array<ArrayBuffer>[] | null = [];
    let size = 0;
    const send = (b: Uint8Array<ArrayBuffer>): void => {
      if (ws.readyState !== WebSocket.OPEN) return;
      // the server reads frames up to 1 MiB: a big paste goes in 32 KiB parts
      for (let i = 0; i < b.length; i += 32768) ws.send(b.subarray(i, i + 32768));
    };
    const flush = (): void => {
      if (held && size > 1 << 20) term.write("\r\n[paste too big, nothing was sent]\r\n");
      held?.forEach(send);
      held = null;
    };
    term.onData((d) => {
      const b = new TextEncoder().encode(d);
      if (!held) return send(b);
      size += b.length;
      if (size > 1 << 20) held.length = 0;
      else held.push(b);
    });
    term.onResize((s) => resize(s.cols, s.rows));
    this.watch = new ResizeObserver(() => fit.fit());
    this.watch.observe(this);
  }

  disconnectedCallback(): void {
    this.watch?.disconnect();
    this.watch = null;
    if (this.ws) this.ws.onclose = this.ws.onmessage = null;
    this.ws?.close();
    this.ws = null;
    this.term?.dispose();
    this.term = null;
  }
}

customElements.define("term-pane", TermPane);
