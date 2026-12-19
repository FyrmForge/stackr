// <fill-from field="tag" fallback="tag:stackr" pattern="^tag:" lower> shows the
// value of the form control named `field` while it is not empty and matches
// `pattern` (trimmed, lower cased with `lower`), else `fallback`. It keeps a
// guide's how-to current as the admin types, and the Copy button of a code
// block holding it.
export function pick(value: string, pattern: string | null, lower: boolean, fallback: string): string {
  let v = value.trim();
  if (lower) v = v.toLowerCase();
  if (v === "") return fallback;
  try {
    if (pattern && !new RegExp(pattern).test(v)) return fallback;
  } catch {
    return fallback;
  }
  return v;
}

class FillFrom extends HTMLElement {
  private form: HTMLFormElement | null = null;

  private update = (): void => {
    const control = this.form?.elements.namedItem(this.getAttribute("field") ?? "") as { value?: unknown } | null | undefined;
    const value = typeof control?.value === "string" ? control.value : "";
    this.textContent = pick(value, this.getAttribute("pattern"), this.hasAttribute("lower"), this.getAttribute("fallback") ?? "");
    const code = this.closest("[data-code]");
    const copy = code?.querySelector<HTMLElement>("[data-copy]");
    if (copy) copy.dataset.copy = code?.querySelector("pre")?.textContent ?? "";
  };

  connectedCallback(): void {
    this.form = this.closest("form");
    this.form?.addEventListener("input", this.update);
    this.update();
  }

  disconnectedCallback(): void {
    this.form?.removeEventListener("input", this.update);
  }
}

customElements.define("fill-from", FillFrom);
