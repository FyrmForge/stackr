export function controlValue(form, name) {
    const control = form?.elements.namedItem(name);
    return typeof control?.value === "string" ? control.value : "";
}
class ShowWhen extends HTMLElement {
    form = null;
    update = () => {
        const value = controlValue(this.form, this.getAttribute("field") ?? "");
        const show = value === this.getAttribute("equals");
        this.hidden = !show;
        this.querySelectorAll("input, select, textarea").forEach((el) => {
            el.disabled = !show;
        });
    };
    connectedCallback() {
        this.form = this.closest("form");
        this.form?.addEventListener("change", this.update);
        this.update();
    }
    disconnectedCallback() {
        this.form?.removeEventListener("change", this.update);
    }
}
customElements.define("show-when", ShowWhen);
