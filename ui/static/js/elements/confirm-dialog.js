class ConfirmDialog extends HTMLElement {
    form = null;
    wrapper = null;
    onClick = (e) => {
        const target = e.target;
        const dialog = this.querySelector("dialog");
        if (!dialog || target.closest("confirm-dialog") !== this)
            return;
        const move = target.closest("[data-next], [data-back]");
        if (move)
            return this.step(move);
        if (target.closest("[data-open]")) {
            const bad = [...(this.closest("form")?.elements ?? [])].find((f) => !this.contains(f) && !f.checkValidity?.());
            if (bad)
                return void bad.reportValidity();
            this.reset();
            dialog.showModal();
            this.querySelector("[data-word]")?.focus();
        }
        else if (target.closest("[data-cancel]")) {
            dialog.close();
            this.reset();
        }
        else if (target.closest("[data-confirm]")) {
            if (this.confirmButton()?.disabled)
                return;
            dialog.close();
            this.dispatchEvent(new CustomEvent("confirmed", { bubbles: true }));
        }
    };
    onEscape = () => this.reset();
    onInput = (e) => {
        const input = e.target;
        if (!input.matches("[data-word]") || input.closest("confirm-dialog") !== this)
            return;
        const button = this.confirmButton();
        if (button)
            button.disabled = input.value !== this.word();
    };
    onSubmit = (e) => {
        if (e.submitter)
            return;
        e.preventDefault();
        this.querySelector("[data-open]")?.click();
    };
    onStepSubmit = (e) => {
        const next = [...this.querySelectorAll("[data-step]")].find((s) => !s.hidden)?.querySelector("[data-next]");
        if (!next || e.target.closest("confirm-dialog") !== this)
            return;
        e.preventDefault();
        e.stopPropagation();
        next.click();
    };
    onConfig = (e) => {
        const sel = this.getAttribute("include");
        if (!sel || e.target !== this.parentElement)
            return;
        const params = e.detail.parameters;
        const fields = new Set();
        this.querySelectorAll(sel).forEach((m) => {
            if (m instanceof HTMLElement && "elements" in m)
                [...m.elements].forEach((f) => fields.add(f));
            else if (m.hasAttribute("name"))
                fields.add(m);
            else
                m.querySelectorAll("[name]").forEach((f) => fields.add(f));
        });
        fields.forEach((f) => {
            const i = f;
            if (!i.name || i.disabled || i.type === "file")
                return;
            if ((i.type === "checkbox" || i.type === "radio") && !i.checked)
                return;
            params.append(i.name, i.value);
        });
    };
    connectedCallback() {
        this.wrapper = this.parentElement;
        this.wrapper?.addEventListener("htmx:configRequest", this.onConfig);
        this.form = this.closest("form");
        this.form?.addEventListener("submit", this.onSubmit);
        this.addEventListener("click", this.onClick);
        this.addEventListener("submit", this.onStepSubmit, true);
        this.addEventListener("input", this.onInput);
        this.addEventListener("cancel", this.onEscape, true);
        this.querySelectorAll("button[data-open]").forEach((b) => (b.disabled = false));
        if (this.hasAttribute("open")) {
            this.reset();
            this.querySelector("dialog")?.showModal();
            const f = this.querySelector("input[type=text]:focus");
            f?.setSelectionRange(f.value.length, f.value.length);
        }
    }
    disconnectedCallback() {
        this.wrapper?.removeEventListener("htmx:configRequest", this.onConfig);
        this.wrapper = null;
        this.form?.removeEventListener("submit", this.onSubmit);
        this.removeEventListener("click", this.onClick);
        this.removeEventListener("submit", this.onStepSubmit, true);
        this.removeEventListener("input", this.onInput);
        this.removeEventListener("cancel", this.onEscape, true);
    }
    step(button) {
        const at = button.closest("[data-step]");
        const to = button.hasAttribute("data-next") ? at?.nextElementSibling : at?.previousElementSibling;
        if (!at || !(to instanceof HTMLElement) || !to.hasAttribute("data-step"))
            return;
        at.hidden = true;
        to.hidden = false;
        to.querySelector("input:not([type=hidden]), button")?.focus();
    }
    word() {
        return this.getAttribute("word") ?? "";
    }
    confirmButton() {
        return this.querySelector("[data-confirm]");
    }
    reset() {
        const input = this.querySelector("[data-word]");
        if (input)
            input.value = "";
        const button = this.confirmButton();
        if (button)
            button.disabled = this.word() !== "";
        const form = this.querySelector("form[data-abort]");
        form?.dispatchEvent(new Event("htmx:abort", { bubbles: true }));
        form?.reset();
        this.querySelectorAll("input[type=password]").forEach((i) => (i.value = ""));
    }
}
customElements.define("confirm-dialog", ConfirmDialog);
export {};
