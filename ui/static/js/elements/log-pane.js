const RANK = { error: 0, warn: 1, info: 2, debug: 3 };
const STATE = { "htmx:sseOpen": "open", "htmx:sseError": "error", "htmx:sseClose": "closed" };
const MAX = 3000;
class LogPane extends HTMLElement {
    observer = null;
    follow = true;
    pinned = 0;
    frame = 0;
    onInput = (e) => {
        const el = e.target;
        if (el.matches("[data-search], [data-level]")) {
            this.filterAll();
            return;
        }
        const lines = this.lines();
        if (!lines)
            return;
        switch (el.dataset.toggle) {
            case "timestamps":
                lines.toggleAttribute("data-no-ts", !el.checked);
                break;
            case "wrap":
                lines.toggleAttribute("data-wrap", el.checked);
                break;
            case "follow":
                this.follow = el.checked;
                this.pinned = 0;
                if (this.follow)
                    this.scrollDown();
                break;
        }
    };
    onState = (e) => {
        this.setAttribute("state", STATE[e.type]);
    };
    onReset = () => {
        const lines = this.lines();
        lines?.replaceChildren();
        this.pinned = 0;
        if (!lines || !this.hasAttribute("gap"))
            return;
        this.removeAttribute("gap");
        const row = document.createElement("div");
        row.className = "text-rw-faint";
        row.dataset.gap = "";
        row.textContent = "Some lines may be missing here.";
        lines.append(row);
    };
    onScroll = () => {
        const l = this.lines();
        if (!l || !this.follow || l.scrollTop >= Math.min(this.pinned, l.scrollHeight - l.clientHeight) - 4)
            return;
        this.follow = false;
        const box = this.querySelector('[data-toggle="follow"]');
        if (box)
            box.checked = false;
    };
    connectedCallback() {
        const level = this.querySelector("[data-level]");
        if (level)
            level.value = this.getAttribute("level") ?? "";
        const search = this.querySelector("[data-search]");
        if (search)
            search.value = this.getAttribute("search") ?? "";
        this.addEventListener("input", this.onInput);
        this.addEventListener("change", this.onInput);
        for (const t of Object.keys(STATE))
            this.addEventListener(t, this.onState);
        this.addEventListener("sse:reset", this.onReset);
        const lines = this.lines();
        if (!lines)
            return;
        lines.addEventListener("scroll", this.onScroll);
        lines.style.overflowAnchor = "none";
        this.observer = new MutationObserver((records) => {
            const over = lines.childElementCount - MAX;
            const before = over > 0 && !this.follow ? lines.scrollHeight : 0;
            if (over > 0) {
                const r = document.createRange();
                r.setStartBefore(lines.children[0]);
                r.setEndAfter(lines.children[over - 1]);
                r.deleteContents();
            }
            if (before)
                lines.scrollTop -= before - lines.scrollHeight;
            const c = this.criteria();
            for (const r of records)
                for (const n of r.addedNodes)
                    if (n instanceof HTMLElement && n.parentNode === lines)
                        this.filter(n, c);
            if (this.follow)
                this.scrollDown();
        });
        this.observer.observe(lines, { childList: true });
        this.filterAll();
    }
    disconnectedCallback() {
        this.observer?.disconnect();
        this.observer = null;
        this.removeEventListener("input", this.onInput);
        this.removeEventListener("change", this.onInput);
        for (const t of Object.keys(STATE))
            this.removeEventListener(t, this.onState);
        this.removeEventListener("sse:reset", this.onReset);
        this.lines()?.removeEventListener("scroll", this.onScroll);
    }
    lines() {
        return this.querySelector("[data-lines]");
    }
    scrollDown() {
        if (this.frame)
            return;
        this.frame = requestAnimationFrame(() => {
            this.frame = 0;
            const lines = this.lines();
            if (!lines || !this.follow)
                return;
            lines.scrollTop = lines.scrollHeight;
            this.pinned = lines.scrollTop;
        });
    }
    filterAll() {
        const c = this.criteria();
        this.pinned = 0;
        if (this.follow)
            this.scrollDown();
        this.lines()?.childNodes.forEach((n) => n instanceof HTMLElement && this.filter(n, c));
    }
    criteria() {
        return {
            min: this.querySelector("[data-level]")?.value ?? "",
            query: (this.querySelector("[data-search]")?.value ?? "").toLowerCase(),
        };
    }
    filter(node, c) {
        const rank = RANK[node.dataset.level ?? ""];
        const levelOK = c.min === "" || rank === undefined || rank <= (RANK[c.min] ?? 3);
        node.hidden = !levelOK || (c.query !== "" && !(node.textContent ?? "").toLowerCase().includes(c.query));
    }
}
customElements.define("log-pane", LogPane);
addEventListener("pagehide", (e) => {
    if (e.persisted)
        return;
    for (const el of document.querySelectorAll("[sse-connect]")) {
        el["htmx-internal-data"]?.sseEventSource?.close();
    }
});
export {};
