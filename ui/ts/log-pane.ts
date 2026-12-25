// <log-pane level="warn" search="timeout"> owns what the reader does with a
// log: follow the tail, filter by minimum level, search, and toggle
// timestamps and wrapping. htmx owns the stream and appends LogLine divs to
// [data-lines]; this element only reads and hides them (the hidden
// attribute), it never builds markup. It mirrors the stream's state onto
// [state] (the CSS words it in [data-status]), keeps the newest MAX lines,
// and scrolling up off the tail turns follow off.
const RANK: Record<string, number> = { error: 0, warn: 1, info: 2, debug: 3 };
const STATE: Record<string, string> = { "htmx:sseOpen": "open", "htmx:sseError": "error", "htmx:sseClose": "closed" };
const MAX = 3000;

class LogPane extends HTMLElement {
  private observer: MutationObserver | null = null;
  private follow = true;
  private pinned = 0; // scrollTop after our own scrollDown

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
    this.lines()?.replaceChildren();
    this.pinned = 0; // the emptied pane sits at the top: not a scroll up
  };

  private onScroll = (): void => {
    const l = this.lines();
    if (!l || !this.follow || l.scrollTop >= this.pinned - 4) return; // only a scroll up stops follow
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
    this.observer = new MutationObserver((records) => {
      for (const r of records) r.addedNodes.forEach((n) => this.filter(n));
      while (lines.childElementCount > MAX) lines.firstElementChild?.remove();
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

  private scrollDown(): void {
    const lines = this.lines();
    if (!lines) return;
    lines.scrollTop = lines.scrollHeight;
    this.pinned = lines.scrollTop;
  }

  private filterAll(): void {
    this.lines()?.childNodes.forEach((n) => this.filter(n));
  }

  // A line shows when its level is at or above the minimum (an unknown
  // level always shows) and its text contains the search, any case.
  private filter(node: Node): void {
    if (!(node instanceof HTMLElement)) return;
    const min = this.querySelector<HTMLSelectElement>("[data-level]")?.value ?? "";
    const query = (this.querySelector<HTMLInputElement>("[data-search]")?.value ?? "").toLowerCase();
    const rank = RANK[node.dataset.level ?? ""];
    const levelOK = min === "" || rank === undefined || rank <= (RANK[min] ?? 3);
    const textOK = query === "" || (node.textContent ?? "").toLowerCase().includes(query);
    node.hidden = !(levelOK && textOK);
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
