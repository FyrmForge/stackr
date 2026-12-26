// <log-pane level="warn" search="timeout"> owns what the reader does with a
// log: follow the tail, filter by minimum level, search, and toggle
// timestamps and wrapping. htmx owns the stream and appends LogLine divs to
// [data-lines]; this element only reads and hides them (the hidden
// attribute), and builds no markup but the row for lines lost to a redraw. It mirrors the stream's state onto
// [state] (the CSS words it in [data-status]), keeps the newest MAX lines,
// and scrolling up off the tail turns follow off.
const RANK: Record<string, number> = { error: 0, warn: 1, info: 2, debug: 3 };
const STATE: Record<string, string> = { "htmx:sseOpen": "open", "htmx:sseError": "error", "htmx:sseClose": "closed" };
const MAX = 3000;

class LogPane extends HTMLElement {
  private observer: MutationObserver | null = null;
  private follow = true;
  private pinned = 0; // scrollTop after our own scroll to the tail
  private frame = 0; // the queued scroll-to-tail, at most one per frame

  private onInput = (e: Event): void => {
    const el = e.target as HTMLInputElement;
    if (el.matches("[data-search], [data-level]")) {
      this.filterAll();
      return;
    }
    const lines = this.lines();
    if (!lines) return;
    switch (el.dataset.toggle) {
      case "timestamps":
        lines.toggleAttribute("data-no-ts", !el.checked);
        break;
      case "wrap":
        lines.toggleAttribute("data-wrap", el.checked);
        break;
      case "follow":
        this.follow = el.checked;
        this.pinned = 0; // the old tail says nothing about a scroll before our jump
        if (this.follow) this.scrollDown();
        break;
    }
  };

  private onState = (e: Event): void => {
    this.setAttribute("state", STATE[e.type]);
  };

  // the stream says what follows does not continue the rows here (a new container,
  // a trimmed run log): empty the pane. Follow stays as the reader left it.
  private onReset = (): void => {
    const lines = this.lines();
    lines?.replaceChildren();
    this.pinned = 0;
    if (!lines || !this.hasAttribute("gap")) return;
    this.removeAttribute("gap"); // main.js: the drawer was drawn again after a lost connection
    const row = document.createElement("div"); // as LogMissing in log_pane.templ
    row.className = "text-rw-faint";
    row.dataset.gap = "";
    row.textContent = "Some lines may be missing here.";
    lines.append(row);
  };

  // only the reader's scroll up stops follow. A trim clamps scrollTop too, and
  // rows may land between our own scroll and its event: neither is one.
  private onScroll = (): void => {
    const l = this.lines();
    if (!l || !this.follow || l.scrollTop >= Math.min(this.pinned, l.scrollHeight - l.clientHeight) - 4) return;
    this.follow = false;
    const box = this.querySelector<HTMLInputElement>('[data-toggle="follow"]');
    if (box) box.checked = false;
  };

  connectedCallback(): void {
    const level = this.querySelector<HTMLSelectElement>("[data-level]");
    if (level) level.value = this.getAttribute("level") ?? "";
    const search = this.querySelector<HTMLInputElement>("[data-search]");
    if (search) search.value = this.getAttribute("search") ?? "";
    this.addEventListener("input", this.onInput);
    this.addEventListener("change", this.onInput);
    for (const t of Object.keys(STATE)) this.addEventListener(t, this.onState);
    this.addEventListener("sse:reset", this.onReset);

    const lines = this.lines();
    if (!lines) return;
    lines.addEventListener("scroll", this.onScroll);
    lines.style.overflowAnchor = "none"; // no second correction from the browser
    this.observer = new MutationObserver((records) => {
      const over = lines.childElementCount - MAX;
      const before = over > 0 && !this.follow ? lines.scrollHeight : 0; // the reader's place, measured once
      if (over > 0) {
        const r = document.createRange(); r.setStartBefore(lines.children[0]); r.setEndAfter(lines.children[over - 1]);
        r.deleteContents();
      }
      if (before) lines.scrollTop -= before - lines.scrollHeight;
      // rows trimmed in this batch are no longer in the box: skip them
      const c = this.criteria();
      for (const r of records) for (const n of r.addedNodes) if (n instanceof HTMLElement && n.parentNode === lines) this.filter(n, c);
      if (this.follow) this.scrollDown();
    });
    this.observer.observe(lines, { childList: true });
    this.filterAll();
  }

  disconnectedCallback(): void {
    this.observer?.disconnect();
    this.observer = null;
    this.removeEventListener("input", this.onInput);
    this.removeEventListener("change", this.onInput);
    for (const t of Object.keys(STATE)) this.removeEventListener(t, this.onState);
    this.removeEventListener("sse:reset", this.onReset);
    this.lines()?.removeEventListener("scroll", this.onScroll);
  }

  private lines(): HTMLElement | null {
    return this.querySelector<HTMLElement>("[data-lines]");
  }

  // one scroll per frame: a batch of rows asks for it once, and the layout is read once
  private scrollDown(): void {
    if (this.frame) return;
    this.frame = requestAnimationFrame(() => {
      this.frame = 0;
      const lines = this.lines();
      if (!lines || !this.follow) return;
      lines.scrollTop = lines.scrollHeight;
      this.pinned = lines.scrollTop;
    });
  }

  private filterAll(): void {
    const c = this.criteria();
    this.pinned = 0; // the list shrinks: not a scroll up
    if (this.follow) this.scrollDown();
    this.lines()?.childNodes.forEach((n) => n instanceof HTMLElement && this.filter(n, c));
  }

  // the filter as the controls say it now, read once per batch
  private criteria(): { min: string; query: string } {
    return {
      min: this.querySelector<HTMLSelectElement>("[data-level]")?.value ?? "",
      query: (this.querySelector<HTMLInputElement>("[data-search]")?.value ?? "").toLowerCase(),
    };
  }

  // A line shows when its level is at or above the minimum (an unknown
  // level always shows) and its text contains the search, any case.
  private filter(node: HTMLElement, c: { min: string; query: string }): void {
    const rank = RANK[node.dataset.level ?? ""];
    const levelOK = c.min === "" || rank === undefined || rank <= (RANK[c.min] ?? 3);
    node.hidden = !levelOK || (c.query !== "" && !(node.textContent ?? "").toLowerCase().includes(c.query));
  }
}

customElements.define("log-pane", LogPane);

// A page going away closes its streams itself: left to the browser, the sse
// extension logs each torn-down stream as an `Event` console error (DECIDE
// 138). Every [sse-connect] on the page, the graph's and job status's too.
// A page kept for back/forward (persisted) keeps them, so a restore
// reconnects.
type Internal = { "htmx-internal-data"?: { sseEventSource?: EventSource } };
addEventListener("pagehide", (e: PageTransitionEvent) => {
  if (e.persisted) return;
  for (const el of document.querySelectorAll("[sse-connect]")) {
    (el as Element & Internal)["htmx-internal-data"]?.sseEventSource?.close();
  }
});
