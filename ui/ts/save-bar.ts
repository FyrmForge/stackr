// <save-bar> is a drawer's or page's one save: it sits sticky after them and
// names every field changed in a form[data-bar] (its label, against the value
// the server sent), marks that field's [data-field], and offers Discard and
// Save. Save posts the changed forms one after another: each answer redraws
// the drawer, so the forms still to go are found again by id and their typed
// values put back before they post. A refusal stops there; what is left stays
// typed and edited. The forms keep their own hx-post; no Save of their own.
type Control = HTMLInputElement | HTMLSelectElement | HTMLTextAreaElement;
type Snap = { el: HTMLFormElement; id: string; vals: (string | boolean)[]; raw: boolean };

// a refused field stays to save, whatever its value now; so does every field
// of a refused form (the server redrew it with the typed values as its own)
const changedCtl = (c: Control): boolean => {
  if (c.getAttribute("aria-invalid") === "true" || c.form?.hasAttribute("data-refused")) return true;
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
  private held: { xhr: object; snaps: Snap[] } | null = null; // other forms' edits while a non-save request redraws the drawer
  private failed = false; // a queued form could not be found again: the bar stays and says so

  private forms(): HTMLFormElement[] {
    return [...(this.drawer?.querySelectorAll<HTMLFormElement>("form[data-bar]") ?? [])];
  }

  private label(c: Control): string {
    const field = c.closest("[data-field]");
    const group = c instanceof HTMLInputElement && c.type === "radio" ? field?.querySelector("legend") : null; // a radio's own label is its choice, the bar names the group
    const el = group ?? c.labels?.[0] ?? field?.querySelector("legend, .label");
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
    if (list) list.textContent = this.failed ? "Some changes were not saved" : names.join(", ");
    this.hidden = names.length === 0 && this.queue.length === 0 && !this.failed;
  };

  private snap(f: HTMLFormElement): Snap {
    return { el: f, id: f.id, vals: controls(f).map(valueOf), raw: f.hasAttribute("data-raw") };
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
    if (!f) {
      // the form changed shape under its queued edit: stop, never drop it silently
      this.queue = [];
      this.failed = true;
      return this.paint();
    }
    this.waiting = f;
    f.requestSubmit();
  }

  // a queued raw Variables form must find its raw text again after the answer redraws the drawer
  private onConfig = (e: Event): void => {
    const d = (e as CustomEvent<{ elt?: Element; parameters?: Record<string, unknown> }>).detail;
    if (this.waiting && d?.elt === this.waiting && d.parameters && this.queue.some((s) => s.raw)) d.parameters.raw = "1";
  };

  private onBefore = (e: Event): void => {
    const d = (e as CustomEvent<{ elt?: Element; xhr?: object }>).detail;
    if (this.waiting && d?.elt === this.waiting) this.xhr = d.xhr ?? null;
    else if (!this.waiting && d?.xhr && d.elt && this.drawer?.contains(d.elt)) {
      // a Raw or Rows switch, a variable's x: it redraws the drawer, so the edits of the other forms are put back after
      const own = d.elt.closest("form");
      this.held = { xhr: d.xhr, snaps: this.forms().filter((f) => f !== own && controls(f).some(changedCtl)).map((f) => this.snap(f)) };
    }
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
      queueMicrotask(() => {
        if (left.map((s) => this.restore(s)).includes(null)) this.failed = true;
        this.paint();
      });
    }
  };

  // each answer settles before the next form posts, so it is found redrawn
  private onSettle = (e?: Event): void => {
    const h = this.held;
    if (h && (e as CustomEvent<{ xhr?: object }> | undefined)?.detail?.xhr === h.xhr) {
      this.held = null;
      h.snaps.forEach((s) => this.restore(s));
    }
    if (this.queue.length && !this.waiting) queueMicrotask(() => this.next());
    else this.paint();
  };

  // Enter in a bar form submits through the bar, so no other edit is lost
  private onSubmit = (e: Event): void => {
    const f = e.target as HTMLFormElement;
    if (!f.matches?.("form[data-bar]") || f === this.waiting) return;
    e.preventDefault();
    e.stopPropagation();
    // a form cannot be submitted again while its own submit event runs
    setTimeout(() => this.save());
  };

  // Enter in a field of a bar form saves through the bar: a form with no
  // submit button and several fields has no implicit submission of its own
  private onKey = (e: KeyboardEvent): void => {
    const t = e.target as Element;
    if (e.key !== "Enter" || !(t instanceof HTMLInputElement) || !t.closest("form[data-bar]") || e.defaultPrevented) return; // a ref pick took it
    e.preventDefault();
    this.save();
  };

  private save(): void {
    this.failed = false;
    // a rename answers with a redirect, so it posts last and no later edit is lost
    const edited = this.forms()
      .filter((f) => controls(f).some(changedCtl))
      .sort((a, b) => Number(a.hasAttribute("data-bar-last")) - Number(b.hasAttribute("data-bar-last")));
    const bad = edited.flatMap(controls).find((c) => !c.checkValidity());
    if (bad) {
      // a bubble cannot show inside a closed accordion row
      for (let d = bad.closest("details"); d; d = d.parentElement?.closest("details") ?? null) d.open = true;
      return void bad.reportValidity();
    }
    this.queue = edited.map((f) => this.snap(f));
    this.next();
  }

  private onClick = (e: Event): void => {
    const el = e.target as Element;
    if (el.closest("[data-bar-discard]")) {
      this.failed = false;
      for (const f of this.forms()) {
        f.reset(); // the drawer hears its reset event
        f.removeAttribute("data-refused"); // ponytail: a refused form resets to its typed values, not the stored ones
      }
      this.paint();
    } else if (el.closest("[data-bar-save]")) this.save();
  };

  connectedCallback(): void {
    this.drawer = this.parentElement;
    this.drawer?.addEventListener("input", this.paint);
    this.drawer?.addEventListener("change", this.paint);
    this.drawer?.addEventListener("submit", this.onSubmit, true);
    this.drawer?.addEventListener("keydown", this.onKey as EventListener);
    document.addEventListener("htmx:configRequest", this.onConfig);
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
    this.drawer?.removeEventListener("keydown", this.onKey as EventListener);
    document.removeEventListener("htmx:configRequest", this.onConfig);
    document.removeEventListener("htmx:beforeRequest", this.onBefore);
    document.removeEventListener("htmx:afterRequest", this.onDone);
    document.removeEventListener("htmx:afterSettle", this.onSettle);
    document.removeEventListener("drawer-closed", this.paint);
    this.removeEventListener("click", this.onClick);
  }
}

customElements.define("save-bar", SaveBar);
