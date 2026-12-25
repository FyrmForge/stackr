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
  // a ticketed shell: the ticket waits here until the dial, the dial happens once
  private ticketed = false;
  private ticket: string | null = null;
  private dialed = false;
  // xterm never loaded: a ticketed pane gives up after 20 s (400 x 50 ms)
  private loadTicks = 0;
  private failed = false;
  private retry: number | undefined;

  connectedCallback(): void {
    if (this.failed) return;
    // the ticket is one use: off the DOM at once, held in memory only
    const t = this.getAttribute("ticket");
    if (t !== null) {
      this.ticketed = true;
      this.ticket = t;
      this.removeAttribute("ticket");
    }
    if (this.ticketed && this.dialed) return;
    // htmx injects the classic scripts async: wait until xterm has loaded.
    if (typeof Terminal === "undefined" || typeof FitAddon === "undefined") {
      if (this.ticketed && ++this.loadTicks > 400) {
        this.failed = true;
        this.ticket = null;
        this.style.color = "#ffffff";
        this.textContent = "The terminal could not load. Reload the page.";
        return;
      }
      this.retry = setTimeout(() => {
        this.retry = undefined;
        if (this.isConnected && !this.term) this.connectedCallback();
      }, 50);
      return;
    }
    const ticket = this.ticket;
    this.ticket = null;
    // Literal black on purpose: a terminal is black in both themes, and the
    // output assumes a dark background.
    const term = new Terminal({ fontSize: 14, cursorBlink: !this.ticketed, theme: { background: "#000000" } });
    const fit = new FitAddon.FitAddon();
    term.loadAddon(fit);
    term.open(this);
    this.term = term;
    fit.fit();
    if (this.ticketed) term.write("Opening shell");

    const url = new URL(this.getAttribute("url") ?? "", location.href);
    url.protocol = location.protocol === "https:" ? "wss:" : "ws:";
    const ws = new WebSocket(url);
    ws.binaryType = "arraybuffer";
    this.ws = ws;
    this.dialed = true;
    const resize = (cols: number, rows: number): void => {
      if (ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify({ type: "resize", cols, rows }));
    };
    let live = false; // bytes have arrived: the opening text is cleared
    ws.onopen = () => {
      if (ticket !== null) ws.send(JSON.stringify({ type: "open", ticket }));
      resize(term.cols, term.rows);
    };
    ws.onmessage = (e) => {
      if (typeof e.data === "string") {
        this.exit = exitFrame(e.data) ?? this.exit;
        return;
      }
      if (!live && this.ticketed) term.write("\x1b[2J\x1b[H");
      live = true;
      term.write(new Uint8Array(e.data as ArrayBuffer));
    };
    ws.onclose = (e) => {
      const x = this.exit;
      const why = x ? ` (exit ${x.code})` : e.reason ? ` ${e.reason}` : "";
      if (this.ticketed && !live && !x) term.write("\r\n[could not connect]\r\n");
      else term.write(x?.reason ? `\r\n[closed: ${x.reason}]\r\n` : `\r\n[disconnected]${why}\r\n`);
      // the page refreshes on this event; without access that is only an error.
      // A dialog open in the shell is mid-answer: its own answer refreshes the row.
      const asking = this.closest("#node-shell")?.querySelector("dialog[open]");
      if (this.ticketed && x?.reason !== "revoked" && !asking) this.dispatchEvent(new CustomEvent("term-closed", { bubbles: true }));
    };
    term.onData((d) => {
      if (ws.readyState !== WebSocket.OPEN) return;
      // the server reads frames up to 1 MiB: a big paste goes in 32 KiB parts
      const b = new TextEncoder().encode(d);
      for (let i = 0; i < b.length; i += 32768) ws.send(b.subarray(i, i + 32768));
    });
    term.onResize((s) => resize(s.cols, s.rows));
    this.watch = new ResizeObserver(() => fit.fit());
    this.watch.observe(this);
  }

  disconnectedCallback(): void {
    clearTimeout(this.retry);
    this.retry = undefined;
    this.watch?.disconnect();
    this.watch = null;
    if (this.ws) this.ws.onclose = null;
    this.ws?.close();
    this.ws = null;
    this.term?.dispose();
    this.term = null;
  }
}

customElements.define("term-pane", TermPane);
