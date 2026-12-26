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
  focus(): void;
};
declare const Terminal: new (opts: object) => Term;
declare const FitAddon: { FitAddon: new () => { fit(): void } };

class TermPane extends HTMLElement {
  private ws: WebSocket | null = null;
  private term: Term | null = null;
  private watch: ResizeObserver | null = null;
  private exit: { code: number; reason?: string } | null = null;
  private words = new Map<string, string>(); // a ticketed shell's words, by exit reason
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
    this.words = new Map(Object.entries(JSON.parse(this.getAttribute("words") ?? "{}")));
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
        this.setAttribute("role", "alert");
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
    this.exit = null;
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
      if (this.ticketed) term.focus(); // not sooner: the modal password dialog is still closing
    };
    ws.onmessage = (e) => {
      if (typeof e.data === "string") {
        const m = JSON.parse(e.data);
        if (m.type === "exit") this.exit = m;
        if (m.type === "ready" && size > 1 << 20) term.write("\r\n[paste too big, nothing was sent]\r\n");
        if (m.type === "ready") held = held?.forEach(send) ?? null;
        return;
      }
      if (!live && this.ticketed) term.write("\x1b[2J\x1b[H");
      live = true;
      term.write(new Uint8Array(e.data as ArrayBuffer));
    };
    ws.onclose = (e) => {
      const x = this.exit;
      let word = `[disconnected]${e.reason ? ` ${e.reason}` : ""}`;
      if (x?.reason) word = (this.ticketed && this.words.get(x.reason)) || `[closed: ${x.reason}]`;
      else if (x) word = x.code ? `[closed: exit ${x.code}]` : "[closed]";
      else if (this.ticketed && !live) word = "[could not connect]";
      term.write(`\r\n${word}\r\n`);
      // the page refreshes on this event; without access that is only an error. A
      // dialog open in the shell answers with a new row, or sends this on its close.
      const asking = this.closest("#node-shell")?.querySelector("dialog[open]");
      if (!this.ticketed || x?.reason === "revoked") return;
      const tell = () => this.dispatchEvent(new CustomEvent("term-closed", { bubbles: true }));
      if (asking) asking.addEventListener("close", tell, { once: true }); else tell();
    };
    // Keys and pastes wait for the ready frame: sent sooner they are lost, or only
    // a paste's tail runs. Past 1 MiB all of it goes, never a part.
    let held: Uint8Array<ArrayBuffer>[] | null = [];
    let size = 0;
    const send = (b: Uint8Array<ArrayBuffer>): void => {
      if (ws.readyState !== WebSocket.OPEN) return;
      // the server reads frames up to 1 MiB: a big paste goes in 32 KiB parts
      for (let i = 0; i < b.length; i += 32768) ws.send(b.subarray(i, i + 32768));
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
    clearTimeout(this.retry);
    this.retry = undefined;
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
