export function pick(value, pattern, lower, fallback) {
    let v = value.trim();
    if (lower)
        v = v.toLowerCase();
    if (v === "")
        return fallback;
    try {
        if (pattern && !new RegExp(pattern).test(v))
            return fallback;
    }
    catch {
        return fallback;
    }
    return v;
}
class FillFrom extends HTMLElement {
    form = null;
    update = () => {
        const control = this.form?.elements.namedItem(this.getAttribute("field") ?? "");
        const value = typeof control?.value === "string" ? control.value : "";
        this.textContent = pick(value, this.getAttribute("pattern"), this.hasAttribute("lower"), this.getAttribute("fallback") ?? "");
        const code = this.closest("[data-code]");
        const copy = code?.querySelector("[data-copy]");
        if (copy)
            copy.dataset.copy = code?.querySelector("pre")?.textContent ?? "";
    };
    connectedCallback() {
        this.form = this.closest("form");
        this.form?.addEventListener("input", this.update);
        this.update();
    }
    disconnectedCallback() {
        this.form?.removeEventListener("input", this.update);
    }
}
customElements.define("fill-from", FillFrom);
