// <save-bar> is a drawer's or page's one save: it sits sticky after them and
// names every field changed in a form[data-bar] (its label, against the value
// the server sent), marks that field's [data-field], and offers Discard and
// Save. Save posts the changed forms one after another: each answer redraws
// the drawer, so the forms still to go are found again by id and their typed
// values put back before they post. A refusal stops there; what is left stays
// typed and edited. The forms keep their own hx-post; no Save of their own.
type Control = HTMLInputElement | HTMLSelectElement | HTMLTextAreaElement;
type Snap = { el: HTMLFormElement; id: string; vals: (string | boolean)[] };

const changedCtl = (c: Control): boolean => {
  if (c instanceof HTMLInputElement && (c.type === "checkbox" || c.type === "radio")) return c.checked !== c.defaultChecked;
  if (c instanceof HTMLSelectElement) {
    // with no option marked selected the browser shows the first one
    const d = Math.max(0, [...c.options].findIndex((o) => o.defaultSelected));
    return c.multiple ? [...c.options].some((o) => o.selected !== o.defaultSelected) : c.selectedIndex !== d;
  }
  return c.value !== c.defaultValue;
};

const controls = (f: HTMLFormElement): Control[] =>
  [...f.elements].filter((e): e is Control => (e instanceof HTMLInputElement && e.type !== "hidden") || e instanceof HTMLSelectElement || e instanceof HTMLTextAreaElement);

const valueOf = (c: Control): string | boolean => (c instanceof HTMLInputElement && (c.type === "checkbox" || c.type === "radio") ? c.checked : c.value);

class SaveBar extends HTMLElement {
  private queue: Snap[] = [];
  private waiting: HTMLFormElement | null = null; // the bar form whose post is out: only its answer moves the queue on
  private xhr: object | null = null;
  private drawer: Element | null = null; // its scope: the drawer panel or the page

  private forms(): HTMLFormElement[] {
    return [...(this.drawer?.querySelectorAll<HTMLFormElement>("form[data-bar]") ?? [])];
  }

  private label(c: Control): string {
    const field = c.closest("[data-field]");
    const el = c.labels?.[0] ?? field?.querySelector("legend, .label");
    if (!el) return c.getAttribute("aria-label") ?? c.name;
    // the label's own words: not its changed and from marks
    const copy = el.cloneNode(true) as Element;
    copy.querySelectorAll("[data-find-skip], [aria-hidden]").forEach((m) => m.remove());
    return (copy.textContent ?? "").replace(/\s+/g, " ").trim();
  }

  private paint = (): void => {
    const names: string[] = [];
    for (const f of this.forms()) {
      for (const field of f.querySelectorAll("[data-field]")) field.removeAttribute("data-edited");
      for (const c of controls(f)) {
        if (!changedCtl(c)) continue;
        c.closest("[data-field]")?.setAttribute("data-edited", "");
        const l = this.label(c);
        if (l && !names.includes(l)) names.push(l);
      }
    }
    const list = this.querySelector<HTMLElement>("[data-bar-list]");
    if (list) list.textContent = names.join(", ");
    this.hidden = names.length === 0 && this.queue.length === 0;
  };

  private snap(f: HTMLFormElement): Snap {
    return { el: f, id: f.id, vals: controls(f).map(valueOf) };
  }

  private restore(s: Snap): HTMLFormElement | null {
    const f = s.el.isConnected ? s.el : s.id ? document.getElementById(s.id) : null;
    if (!(f instanceof HTMLFormElement)) return null;
    const cs = controls(f);
    if (cs.length !== s.vals.length) return null; // the form changed shape: nothing safe to put back
    cs.forEach((c, i) => {
      const v = s.vals[i];
      if (typeof v === "boolean") (c as HTMLInputElement).checked = v;
      else c.value = v;
    });
    // the drawer counts it edited again (its own input listener)
    cs[0]?.dispatchEvent(new Event("input", { bubbles: true }));
    return f;
  }

  private next(): void {
    const s = this.queue.shift();
    if (!s) return this.paint();
    const f = this.restore(s);
    if (!f) return this.next();
    this.waiting = f;
    f.requestSubmit();
  }

  private onBefore = (e: Event): void => {
    const d = (e as CustomEvent<{ elt?: Element; xhr?: object }>).detail;
    if (this.waiting && d?.elt === this.waiting) this.xhr = d.xhr ?? null;
  };

  // the answer is matched by its xhr: its form is gone from the page by now
  private onDone = (e: Event): void => {
    const d = (e as CustomEvent<{ successful?: boolean; xhr?: { status: number } }>).detail;
    if (!this.xhr || d?.xhr !== this.xhr) return;
    this.waiting = null;
    this.xhr = null;
    if (!d.successful || (d.xhr?.status ?? 0) >= 400) {
      // refused: its form came back with the reason; the rest stay typed
      const left = this.queue;
      this.queue = [];
      queueMicrotask(() => left.forEach((s) => this.restore(s)));
    }
  };

  // each answer settles before the next form posts, so it is found redrawn
  private onSettle = (): void => {
    if (this.queue.length && !this.waiting) queueMicrotask(() => this.next());
    else this.paint();
  };

  // Enter in a bar form submits through the bar, so no other edit is lost
  private onSubmit = (e: Event): void => {
    const f = e.target as HTMLFormElement;
    if (!f.matches?.("form[data-bar]") || f === this.waiting) return;
    e.preventDefault();
    e.stopPropagation();
    this.save();
  };

  private save(): void {
    const edited = this.forms().filter((f) => controls(f).some(changedCtl));
    const bad = edited.flatMap(controls).find((c) => !c.checkValidity());
    if (bad) return void bad.reportValidity();
    this.queue = edited.map((f) => this.snap(f));
    this.next();
  }

  private onClick = (e: Event): void => {
    const el = e.target as Element;
    if (el.closest("[data-bar-discard]")) {
      for (const f of this.forms()) f.reset(); // the drawer hears its reset event
      this.paint();
    } else if (el.closest("[data-bar-save]")) this.save();
  };

  connectedCallback(): void {
    this.drawer = this.parentElement;
    this.drawer?.addEventListener("input", this.paint);
    this.drawer?.addEventListener("change", this.paint);
    this.drawer?.addEventListener("submit", this.onSubmit, true);
    document.addEventListener("htmx:beforeRequest", this.onBefore);
    document.addEventListener("htmx:afterRequest", this.onDone);
    document.addEventListener("htmx:afterSettle", this.onSettle);
    document.addEventListener("drawer-closed", this.paint);
    this.addEventListener("click", this.onClick);
    this.paint();
  }

  disconnectedCallback(): void {
    this.drawer?.removeEventListener("input", this.paint);
    this.drawer?.removeEventListener("change", this.paint);
    this.drawer?.removeEventListener("submit", this.onSubmit, true);
    document.removeEventListener("htmx:beforeRequest", this.onBefore);
    document.removeEventListener("htmx:afterRequest", this.onDone);
    document.removeEventListener("htmx:afterSettle", this.onSettle);
    document.removeEventListener("drawer-closed", this.paint);
    this.removeEventListener("click", this.onClick);
  }
}

customElements.define("save-bar", SaveBar);
