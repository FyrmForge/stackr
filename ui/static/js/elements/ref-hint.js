const OPEN = /\$\{\{\s*([\w.[\]-]*)$/;
const REF = /\$\{\{([^}]*)\}\}/g;
class RefHint extends HTMLElement {
    at = 0;
    ready = false;
    field() {
        return this.querySelector("input:not([type=hidden]), textarea");
    }
    items() {
        return [...this.querySelectorAll("[data-refs] [data-ref]")];
    }
    menu() {
        return this.querySelector("[data-menu]");
    }
    typed(f) {
        return OPEN.exec(f.value.slice(0, f.selectionStart ?? 0));
    }
    shown() {
        return [...this.menu().children];
    }
    close() {
        this.menu().hidden = true;
    }
    offer() {
        const f = this.field();
        const m = f && this.typed(f);
        if (!m)
            return this.close();
        const hits = this.items().filter((li) => li.dataset.ref.includes(m[1]));
        const menu = this.menu();
        menu.replaceChildren(...hits.slice(0, 8).map((li) => li.cloneNode(true)));
        this.at = 0;
        menu.hidden = hits.length === 0;
        this.mark();
    }
    mark() {
        this.shown().forEach((li, i) => {
            li.setAttribute("aria-selected", String(i === this.at));
            li.classList.toggle("bg-rw-inset", i === this.at);
        });
    }
    pick(li) {
        const f = this.field();
        const m = f && this.typed(f);
        if (!f || !m)
            return;
        const end = f.selectionStart ?? 0;
        const head = f.value.slice(0, end - m[0].length) + "${{ " + li.dataset.ref + " }}";
        f.value = head + f.value.slice(end).replace(/^\s*\}\}/, "");
        f.setSelectionRange(head.length, head.length);
        this.close();
        f.dispatchEvent(new Event("input", { bubbles: true }));
    }
    unknown(value) {
        const names = this.items().map((li) => li.dataset.ref);
        return [...value.matchAll(REF)]
            .map((m) => m[1].trim())
            .filter((r) => {
            if (/^(org\.)?params\.[\w-]+\.[\w-]+$/.test(r))
                return !names.includes(r);
            const t = /^tile\.([\w-]+)\.\w+$/.exec(r);
            return t ? !names.some((n) => n.startsWith(`tile.${t[1]}.`)) : false;
        });
    }
    warn() {
        const f = this.field();
        const w = this.querySelector("[data-warn]");
        if (!f || !w)
            return;
        const bad = this.ready ? this.unknown(f.value) : [];
        w.textContent = bad.length ? `Not found: ${bad.join(", ")}` : "";
        w.hidden = bad.length === 0;
    }
    onKey = (e) => {
        const hits = this.shown();
        if (this.menu().hidden || hits.length === 0)
            return;
        if (e.key === "ArrowDown" || e.key === "ArrowUp") {
            this.at = (this.at + (e.key === "ArrowDown" ? 1 : hits.length - 1)) % hits.length;
            this.mark();
        }
        else if (e.key === "Enter" || e.key === "Tab") {
            this.pick(hits[this.at]);
        }
        else if (e.key === "Escape") {
            this.close();
        }
        else
            return;
        e.preventDefault();
    };
    onInput = () => {
        this.offer();
        this.warn();
    };
    onDown = (e) => {
        const li = e.target.closest("[data-menu] [data-ref]");
        if (!li)
            return;
        e.preventDefault();
        this.pick(li);
    };
    onSwap = () => {
        this.ready = true;
        if (this.contains(document.activeElement))
            this.offer();
        this.warn();
    };
    connectedCallback() {
        this.addEventListener("keydown", this.onKey);
        this.addEventListener("input", this.onInput);
        this.addEventListener("mousedown", this.onDown);
        this.addEventListener("htmx:afterSwap", this.onSwap);
        this.addEventListener("focusout", () => this.close());
    }
    disconnectedCallback() {
        this.removeEventListener("keydown", this.onKey);
        this.removeEventListener("input", this.onInput);
        this.removeEventListener("mousedown", this.onDown);
        this.removeEventListener("htmx:afterSwap", this.onSwap);
    }
}
customElements.define("ref-hint", RefHint);
export {};
