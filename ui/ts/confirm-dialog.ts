// <confirm-dialog word="uploads"> guards a destructive action. It opens its
// <dialog> from [data-open], closes on [data-cancel], and on [data-confirm]
// fires a bubbling "confirmed" event; the wrapper's hx-trigger does the post.
// With a word set, [data-confirm] stays disabled until [data-word] matches.
// As a guided dialog (the add connector one), [data-next]/[data-back] show
// the next or previous [data-step] sibling; the server renders which one
// starts visible. A confirm nested inside keeps its clicks to itself.
class ConfirmDialog extends HTMLElement {
  private form: HTMLFormElement | null = null;
  private wrapper: HTMLElement | null = null;
  private onClick = (e: Event): void => {
    const target = e.target as Element;
    const dialog = this.querySelector("dialog");
    if (!dialog || target.closest("confirm-dialog") !== this) return;
    const move = target.closest("[data-next], [data-back]");
    if (move) return this.step(move);
    if (target.closest("[data-open]")) {
      // a confirm inside a form asks only once the form's own fields are valid
      const bad = [...(this.closest("form")?.elements ?? [])].find(
        (f) => !this.contains(f) && !(f as HTMLInputElement).checkValidity?.(),
      ) as HTMLInputElement | undefined;
      if (bad) return void bad.reportValidity();
      this.reset();
      dialog.showModal();
      this.querySelector<HTMLInputElement>("[data-word]")?.focus();
    } else if (target.closest("[data-cancel]")) {
      dialog.close();
      this.reset();
    } else if (target.closest("[data-confirm]")) {
      if (this.confirmButton()?.disabled) return;
      dialog.close();
      this.dispatchEvent(new CustomEvent("confirmed", { bubbles: true }));
    }
  };

  // Escape closes the dialog too: a half-typed word must not stay behind.
  private onEscape = (): void => this.reset();

  private onInput = (e: Event): void => {
    const input = e.target as HTMLInputElement;
    if (!input.matches("[data-word]") || input.closest("confirm-dialog") !== this) return;
    const button = this.confirmButton();
    if (button) button.disabled = input.value !== this.word();
  };

  // Enter in a field of a form whose submit is this confirm asks instead of
  // posting: a submit with no submit button behind it opens the dialog.
  private onSubmit = (e: Event): void => {
    if ((e as SubmitEvent).submitter) return;
    e.preventDefault();
    this.querySelector<HTMLElement>("[data-open]")?.click();
  };

  // Enter in a guided dialog's early step submits through the hidden last
  // step's button: it moves on instead, so no later screen is skipped.
  private onStepSubmit = (e: Event): void => {
    const next = [...this.querySelectorAll<HTMLElement>("[data-step]")].find((s) => !s.hidden)?.querySelector<HTMLElement>("[data-next]");
    if (!next || (e.target as Element).closest("confirm-dialog") !== this) return;
    e.preventDefault();
    e.stopPropagation();
    next.click();
  };

  // include="sel": the wrapper's request also carries every field inside this
  // element matching sel, as a form would (ticks only when checked). htmx's own
  // "find sel" returns only the first match.
  private onConfig = (e: Event): void => {
    const sel = this.getAttribute("include");
    if (!sel || e.target !== this.parentElement) return;
    const params = (e as CustomEvent).detail.parameters as FormData;
    const fields = new Set<Element>();
    this.querySelectorAll(sel).forEach((m) => {
      if (m instanceof HTMLElement && "elements" in m) [...(m as HTMLFormElement).elements].forEach((f) => fields.add(f));
      else if (m.hasAttribute("name")) fields.add(m);
      else m.querySelectorAll("[name]").forEach((f) => fields.add(f));
    });
    fields.forEach((f) => {
      const i = f as HTMLInputElement;
      if (!i.name || i.disabled || i.type === "file") return;
      if ((i.type === "checkbox" || i.type === "radio") && !i.checked) return;
      params.append(i.name, i.value);
    });
  };

  connectedCallback(): void {
    this.wrapper = this.parentElement;
    this.wrapper?.addEventListener("htmx:configRequest", this.onConfig);
    this.form = this.closest("form");
    this.form?.addEventListener("submit", this.onSubmit);
    this.addEventListener("click", this.onClick);
    this.addEventListener("submit", this.onStepSubmit, true);
    this.addEventListener("input", this.onInput);
    this.addEventListener("cancel", this.onEscape, true);
    // rendered disabled so a click before this element upgrades is not lost
    this.querySelectorAll<HTMLButtonElement>("button[data-open]").forEach((b) => (b.disabled = false));
    // open: the server answered with the question (a promote's plan).
    if (this.hasAttribute("open")) {
      this.reset();
      this.querySelector("dialog")?.showModal();
      // a prefilled field takes the cursor at its end
      const f = this.querySelector<HTMLInputElement>("input[type=text]:focus");
      f?.setSelectionRange(f.value.length, f.value.length);
    }
  }

  disconnectedCallback(): void {
    this.wrapper?.removeEventListener("htmx:configRequest", this.onConfig);
    this.wrapper = null;
    this.form?.removeEventListener("submit", this.onSubmit);
    this.removeEventListener("click", this.onClick);
    this.removeEventListener("submit", this.onStepSubmit, true);
    this.removeEventListener("input", this.onInput);
    this.removeEventListener("cancel", this.onEscape, true);
  }

  private step(button: Element): void {
    const at = button.closest<HTMLElement>("[data-step]");
    const to = button.hasAttribute("data-next") ? at?.nextElementSibling : at?.previousElementSibling;
    if (!at || !(to instanceof HTMLElement) || !to.hasAttribute("data-step")) return;
    at.hidden = true;
    to.hidden = false;
    to.querySelector<HTMLElement>("input:not([type=hidden]), button")?.focus();
  }

  private word(): string {
    return this.getAttribute("word") ?? "";
  }

  private confirmButton(): HTMLButtonElement | null {
    return this.querySelector<HTMLButtonElement>("[data-confirm]");
  }

  // Every open starts blank: a typed word never carries to the next open.
  private reset(): void {
    const input = this.querySelector<HTMLInputElement>("[data-word]");
    if (input) input.value = "";
    const button = this.confirmButton();
    if (button) button.disabled = this.word() !== "";
    // data-abort: drop the request in flight, and keep no typed password
    const form = this.querySelector<HTMLFormElement>("form[data-abort]");
    form?.dispatchEvent(new Event("htmx:abort", { bubbles: true }));
    form?.reset();
    // a password typed here never stays behind a Cancel, abort or not
    this.querySelectorAll<HTMLInputElement>("input[type=password]").forEach((i) => (i.value = ""));
  }
}

customElements.define("confirm-dialog", ConfirmDialog);
