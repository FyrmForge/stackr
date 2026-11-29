const changedCtl = (c) => {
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
    forms() {
        return [...(this.drawer?.querySelectorAll("form[data-bar]") ?? [])];
    }
    label(c) {
        const field = c.closest("[data-field]");
        const el = c.labels?.[0] ?? field?.querySelector("legend, .label");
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
            list.textContent = names.join(", ");
        this.hidden = names.length === 0 && this.queue.length === 0;
    };
    snap(f) {
        return { el: f, id: f.id, vals: controls(f).map(valueOf) };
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
        if (!f)
            return this.next();
        this.waiting = f;
        f.requestSubmit();
    }
    onBefore = (e) => {
        const d = e.detail;
        if (this.waiting && d?.elt === this.waiting)
            this.xhr = d.xhr ?? null;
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
            queueMicrotask(() => left.forEach((s) => this.restore(s)));
        }
    };
    onSettle = () => {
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
        this.save();
    };
    save() {
        const edited = this.forms().filter((f) => controls(f).some(changedCtl));
        const bad = edited.flatMap(controls).find((c) => !c.checkValidity());
        if (bad)
            return void bad.reportValidity();
        this.queue = edited.map((f) => this.snap(f));
        this.next();
    }
    onClick = (e) => {
        const el = e.target;
        if (el.closest("[data-bar-discard]")) {
            for (const f of this.forms())
                f.reset();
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
        document.removeEventListener("htmx:beforeRequest", this.onBefore);
        document.removeEventListener("htmx:afterRequest", this.onDone);
        document.removeEventListener("htmx:afterSettle", this.onSettle);
        document.removeEventListener("drawer-closed", this.paint);
        this.removeEventListener("click", this.onClick);
    }
}
customElements.define("save-bar", SaveBar);
export {};
