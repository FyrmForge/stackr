// <ref-hint> wraps one <input> or <textarea>. Its first focus loads the
// references [data-refs] lists (htmx swaps <li data-ref> in, names only).
// Typing "${{" then offers them in [data-menu]: arrows move, Enter or Tab
// writes one, Escape closes. A reference the list lacks shows in [data-warn]
// before the form is saved: a param by its name, a tile by its slug (slice
// tiles publish more outputs than the list shows), so the check never
// flags a valid output.
const OPEN = /\$\{\{\s*([\w.[\]-]*)$/;
const REF = /\$\{\{([^}]*)\}\}/g;

class RefHint extends HTMLElement {
  private at = 0;
  private ready = false;

  private field(): HTMLInputElement | HTMLTextAreaElement | null {
    return this.querySelector("input:not([type=hidden]), textarea");
  }

  private items(): HTMLElement[] {
    return [...this.querySelectorAll<HTMLElement>("[data-refs] [data-ref]")];
  }

  private menu(): HTMLElement {
    return this.querySelector<HTMLElement>("[data-menu]")!;
  }

  private typed(f: HTMLInputElement | HTMLTextAreaElement): RegExpExecArray | null {
    return OPEN.exec(f.value.slice(0, f.selectionStart ?? 0));
  }

  private shown(): HTMLElement[] {
    return [...this.menu().children] as HTMLElement[];
  }

  private close(): void {
    this.menu().hidden = true;
  }

  private offer(): void {
    const f = this.field();
    const m = f && this.typed(f);
    if (!m) return this.close();
    const hits = this.items().filter((li) => li.dataset.ref!.includes(m[1]));
    const menu = this.menu();
    menu.replaceChildren(...hits.slice(0, 8).map((li) => li.cloneNode(true)));
    this.at = 0;
    menu.hidden = hits.length === 0;
    this.mark();
  }

  private mark(): void {
    this.shown().forEach((li, i) => {
      li.setAttribute("aria-selected", String(i === this.at));
      li.classList.toggle("bg-rw-inset", i === this.at);
    });
  }

  private pick(li: HTMLElement): void {
    const f = this.field();
    const m = f && this.typed(f);
    if (!f || !m) return;
    const end = f.selectionStart ?? 0;
    const head = f.value.slice(0, end - m[0].length) + "${{ " + li.dataset.ref + " }}";
    f.value = head + f.value.slice(end).replace(/^\s*\}\}/, "");
    f.setSelectionRange(head.length, head.length);
    this.close();
    f.dispatchEvent(new Event("input", { bubbles: true }));
  }

  private unknown(value: string): string[] {
    const names = this.items().map((li) => li.dataset.ref!);
    return [...value.matchAll(REF)]
      .map((m) => m[1].trim())
      .filter((r) => {
        if (/^(org\.)?params\.[\w-]+\.[\w-]+$/.test(r)) return !names.includes(r);
        const t = /^tile\.([\w-]+)\.\w+$/.exec(r);
        return t ? !names.some((n) => n.startsWith(`tile.${t[1]}.`)) : false;
      });
  }

  private warn(): void {
    const f = this.field();
    const w = this.querySelector<HTMLElement>("[data-warn]");
    if (!f || !w) return;
    const bad = this.ready ? this.unknown(f.value) : [];
    w.textContent = bad.length ? `Not found: ${bad.join(", ")}` : "";
    w.hidden = bad.length === 0;
  }

  private onKey = (e: KeyboardEvent): void => {
    const hits = this.shown();
    if (this.menu().hidden || hits.length === 0) return;
    if (e.key === "ArrowDown" || e.key === "ArrowUp") {
      this.at = (this.at + (e.key === "ArrowDown" ? 1 : hits.length - 1)) % hits.length;
      this.mark();
    } else if (e.key === "Enter" || e.key === "Tab") {
      this.pick(hits[this.at]);
    } else if (e.key === "Escape") {
      this.close();
    } else return;
    e.preventDefault();
  };

  private onInput = (): void => {
    this.offer();
    this.warn();
  };

  private onDown = (e: Event): void => {
    const li = (e.target as Element).closest<HTMLElement>("[data-menu] [data-ref]");
    if (!li) return;
    e.preventDefault(); // the field keeps focus and its caret
    this.pick(li);
  };

  // the list may land after "${{" was typed: offer it then
  private onSwap = (): void => {
    this.ready = true;
    if (this.contains(document.activeElement)) this.offer();
    this.warn();
  };

  connectedCallback(): void {
    this.addEventListener("keydown", this.onKey);
    this.addEventListener("input", this.onInput);
    this.addEventListener("mousedown", this.onDown);
    this.addEventListener("htmx:afterSwap", this.onSwap);
    this.addEventListener("focusout", () => this.close());
  }

  disconnectedCallback(): void {
    this.removeEventListener("keydown", this.onKey);
    this.removeEventListener("input", this.onInput);
    this.removeEventListener("mousedown", this.onDown);
    this.removeEventListener("htmx:afterSwap", this.onSwap);
  }
}

customElements.define("ref-hint", RefHint);
