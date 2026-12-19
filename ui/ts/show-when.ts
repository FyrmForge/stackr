// <show-when field="mode" equals="headscale"> shows its content only while
// the form control named `field` holds `equals`. Hidden controls are
// disabled, so they are neither submitted nor validated.
// The value of the control named name: a select or input, or the picked one
// of a radio group (the form hands those back as a RadioNodeList).
export function controlValue(form: HTMLFormElement | null, name: string): string {
  const control = form?.elements.namedItem(name) as { value?: unknown } | null | undefined;
  return typeof control?.value === "string" ? control.value : "";
}

class ShowWhen extends HTMLElement {
  private form: HTMLFormElement | null = null;

  private update = (): void => {
    const value = controlValue(this.form, this.getAttribute("field") ?? "");
    const show = value === this.getAttribute("equals");
    this.hidden = !show;
    this.querySelectorAll<HTMLInputElement | HTMLSelectElement | HTMLTextAreaElement>("input, select, textarea").forEach((el) => {
      el.disabled = !show;
    });
  };

  connectedCallback(): void {
    this.form = this.closest("form");
    this.form?.addEventListener("change", this.update);
    this.update();
  }

  disconnectedCallback(): void {
    this.form?.removeEventListener("change", this.update);
  }
}

customElements.define("show-when", ShowWhen);
