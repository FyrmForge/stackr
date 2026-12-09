const changedCtl = (c) => {
    if (c.getAttribute("aria-invalid") === "true" || c.form?.hasAttribute("data-refused"))
        return true;
    if (c instanceof HTMLInputElement && (c.type === "checkbox" || c.type === "radio"))
        return c.checked !== c.defaultChecked;
    if (c instanceof HTMLSelectElement) {
        const d = Math.max(0, [...c.options].findIndex((o) => o.defaultSelected));
        return c.multiple ? [...c.options].some((o) => o.selected !== o.defaultSelected) : c.selectedIndex !== d;
    }
    return c.value !== c.defaultValue;
};
const controls = (f) => [...f.elements].filter((e) => (e instanceof HTMLInputElement && e.type !== "hidden") || e instanceof HTMLSelectElement || e instanceof HTMLTextAreaElement);
const valueOf = (c) => (c instanceof HTMLInputElement && (c.type === "checkbox" || c.type === "radio") ? c.checked : c.value);
class SaveBar extends HTMLElement {
    queue = [];
    waiting = null;
    xhr = null;
    drawer = null;
    held = null;
    failed = false;
    forms() {
        return [...(this.drawer?.querySelectorAll("form[data-bar]") ?? [])];
    }
    label(c) {
        const field = c.closest("[data-field]");
        const group = c instanceof HTMLInputElement && c.type === "radio" ? field?.querySelector("legend") : null;
        const el = group ?? c.labels?.[0] ?? field?.querySelector("legend, .label");
        if (!el)
            return c.getAttribute("aria-label") ?? c.name;
        const copy = el.cloneNode(true);
        copy.querySelectorAll("[data-find-skip], [aria-hidden]").forEach((m) => m.remove());
        return (copy.textContent ?? "").replace(/\s+/g, " ").trim();
    }
    paint = () => {
        const names = [];
        for (const f of this.forms()) {
            for (const field of f.querySelectorAll("[data-field]"))
                field.removeAttribute("data-edited");
            for (const c of controls(f)) {
                if (!changedCtl(c))
                    continue;
                c.closest("[data-field]")?.setAttribute("data-edited", "");
                const l = this.label(c);
                if (l && !names.includes(l))
                    names.push(l);
            }
        }
        const list = this.querySelector("[data-bar-list]");
        if (list)
            list.textContent = this.failed ? "Some changes were not saved" : names.join(", ");
        this.hidden = names.length === 0 && this.queue.length === 0 && !this.failed;
    };
    snap(f) {
        return { el: f, id: f.id, vals: controls(f).map(valueOf), raw: f.hasAttribute("data-raw") };
    }
    restore(s) {
        const f = s.el.isConnected ? s.el : s.id ? document.getElementById(s.id) : null;
        if (!(f instanceof HTMLFormElement))
            return null;
        const cs = controls(f);
        if (cs.length !== s.vals.length)
            return null;
        cs.forEach((c, i) => {
            const v = s.vals[i];
            if (typeof v === "boolean")
                c.checked = v;
            else
                c.value = v;
        });
        cs[0]?.dispatchEvent(new Event("input", { bubbles: true }));
        return f;
    }
    next() {
        const s = this.queue.shift();
        if (!s)
            return this.paint();
        const f = this.restore(s);
        if (!f) {
            this.queue = [];
            this.failed = true;
            return this.paint();
        }
        this.waiting = f;
        f.requestSubmit();
    }
    onConfig = (e) => {
        const d = e.detail;
        if (this.waiting && d?.elt === this.waiting && d.parameters && this.queue.some((s) => s.raw))
            d.parameters.raw = "1";
    };
    onBefore = (e) => {
        const d = e.detail;
        if (this.waiting && d?.elt === this.waiting)
            this.xhr = d.xhr ?? null;
        else if (!this.waiting && d?.xhr && d.elt && this.drawer?.contains(d.elt)) {
            const own = d.elt.closest("form");
            this.held = { xhr: d.xhr, snaps: this.forms().filter((f) => f !== own && controls(f).some(changedCtl)).map((f) => this.snap(f)) };
        }
    };
    onDone = (e) => {
        const d = e.detail;
        if (!this.xhr || d?.xhr !== this.xhr)
            return;
        this.waiting = null;
        this.xhr = null;
        if (!d.successful || (d.xhr?.status ?? 0) >= 400) {
            const left = this.queue;
            this.queue = [];
            queueMicrotask(() => {
                if (left.map((s) => this.restore(s)).includes(null))
                    this.failed = true;
                this.paint();
            });
        }
    };
    onSettle = (e) => {
        const h = this.held;
        if (h && e?.detail?.xhr === h.xhr) {
            this.held = null;
            h.snaps.forEach((s) => this.restore(s));
        }
        if (this.queue.length && !this.waiting)
            queueMicrotask(() => this.next());
        else
            this.paint();
    };
    onSubmit = (e) => {
        const f = e.target;
        if (!f.matches?.("form[data-bar]") || f === this.waiting)
            return;
        e.preventDefault();
        e.stopPropagation();
        setTimeout(() => this.save());
    };
    onKey = (e) => {
        const t = e.target;
        if (e.key !== "Enter" || !(t instanceof HTMLInputElement) || !t.closest("form[data-bar]") || e.defaultPrevented)
            return;
        e.preventDefault();
        this.save();
    };
    save() {
        this.failed = false;
        const edited = this.forms()
            .filter((f) => controls(f).some(changedCtl))
            .sort((a, b) => Number(a.hasAttribute("data-bar-last")) - Number(b.hasAttribute("data-bar-last")));
        const bad = edited.flatMap(controls).find((c) => !c.checkValidity());
        if (bad) {
            for (let d = bad.closest("details"); d; d = d.parentElement?.closest("details") ?? null)
                d.open = true;
            return void bad.reportValidity();
        }
        this.queue = edited.map((f) => this.snap(f));
        this.next();
    }
    onClick = (e) => {
        const el = e.target;
        if (el.closest("[data-bar-discard]")) {
            this.failed = false;
            for (const f of this.forms()) {
                f.reset();
                f.removeAttribute("data-refused");
            }
            this.paint();
        }
        else if (el.closest("[data-bar-save]"))
            this.save();
    };
    connectedCallback() {
        this.drawer = this.parentElement;
        this.drawer?.addEventListener("input", this.paint);
        this.drawer?.addEventListener("change", this.paint);
        this.drawer?.addEventListener("submit", this.onSubmit, true);
        this.drawer?.addEventListener("keydown", this.onKey);
        document.addEventListener("htmx:configRequest", this.onConfig);
        document.addEventListener("htmx:beforeRequest", this.onBefore);
        document.addEventListener("htmx:afterRequest", this.onDone);
        document.addEventListener("htmx:afterSettle", this.onSettle);
        document.addEventListener("drawer-closed", this.paint);
        this.addEventListener("click", this.onClick);
        this.paint();
    }
    disconnectedCallback() {
        this.drawer?.removeEventListener("input", this.paint);
        this.drawer?.removeEventListener("change", this.paint);
        this.drawer?.removeEventListener("submit", this.onSubmit, true);
        this.drawer?.removeEventListener("keydown", this.onKey);
        document.removeEventListener("htmx:configRequest", this.onConfig);
        document.removeEventListener("htmx:beforeRequest", this.onBefore);
        document.removeEventListener("htmx:afterRequest", this.onDone);
        document.removeEventListener("htmx:afterSettle", this.onSettle);
        document.removeEventListener("drawer-closed", this.paint);
        this.removeEventListener("click", this.onClick);
    }
}
customElements.define("save-bar", SaveBar);
export {};
