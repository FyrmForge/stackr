const DISMISS_MS = 4000;
const FADE_MS = 500;
const RECONNECT_MS = 10000;
const POLL_TIMEOUT_MS = 15000;
const RECONNECTING = "Reconnecting\u2026";
const polls = new WeakSet();
function background(d) {
    const from = d.requestConfig?.elt ?? d.elt;
    if (from && polls.has(from))
        return true;
    const t = d.elt?.closest("[hx-trigger]")?.getAttribute("hx-trigger") ?? "";
    return /\bevery\b/.test(t);
}
class FlashToast extends HTMLElement {
    timer = 0;
    failingSince = 0;
    reconnecting = false;
    onClick = () => this.dismiss();
    onResponseError = (e) => {
        if (e.defaultPrevented)
            return;
        const d = e.detail;
        if (background(d)) {
            const page = d.elt?.getAttribute("hx-target") === "#banners";
            if (![401, 403].includes(d.xhr.status) && !(page && d.xhr.status === 404))
                return this.backgroundFailed();
            this.reconnecting = false;
            return this.show("error", "Access ended. Reload the page.");
        }
        this.show("error", `Request failed: ${d.xhr.status} ${d.xhr.statusText}`.trim());
    };
    onSendError = (e) => {
        if (background(e.detail))
            return this.backgroundFailed();
        this.show("error", "The server did not answer. Check your connection and try again.");
    };
    onConfigRequest = (e) => {
        const d = e.detail;
        if (background(d)) {
            d.timeout = POLL_TIMEOUT_MS;
            if (d.elt)
                polls.add(d.elt);
        }
    };
    onTimeout = (e) => {
        if (background(e.detail))
            this.backgroundFailed();
    };
    onVisible = () => {
        if (document.visibilityState === "visible")
            this.failingSince = 0;
    };
    onAfterRequest = (e) => {
        const d = e.detail;
        if (!d.successful || !background(d))
            return;
        this.failingSince = 0;
        if (this.reconnecting) {
            this.reconnecting = false;
            this.dismiss();
        }
    };
    backgroundFailed() {
        if (document.getElementById("stale-page")?.hidden === false)
            return;
        const now = Date.now();
        if (!this.failingSince)
            this.failingSince = now;
        if (this.reconnecting || now - this.failingSince < RECONNECT_MS)
            return;
        this.reconnecting = true;
        this.show("warning", RECONNECTING);
    }
    connectedCallback() {
        this.addEventListener("click", this.onClick);
        document.addEventListener("htmx:responseError", this.onResponseError);
        document.addEventListener("htmx:sendError", this.onSendError);
        document.addEventListener("htmx:afterRequest", this.onAfterRequest);
        document.addEventListener("htmx:configRequest", this.onConfigRequest);
        document.addEventListener("htmx:timeout", this.onTimeout);
        document.addEventListener("visibilitychange", this.onVisible);
        this.arm();
    }
    disconnectedCallback() {
        window.clearTimeout(this.timer);
        this.removeEventListener("click", this.onClick);
        document.removeEventListener("htmx:responseError", this.onResponseError);
        document.removeEventListener("htmx:sendError", this.onSendError);
        document.removeEventListener("htmx:afterRequest", this.onAfterRequest);
        document.removeEventListener("htmx:configRequest", this.onConfigRequest);
        document.removeEventListener("htmx:timeout", this.onTimeout);
        document.removeEventListener("visibilitychange", this.onVisible);
    }
    show(kind, message) {
        this.removeAttribute("leaving");
        this.setAttribute("kind", kind);
        this.textContent = message;
        this.arm();
    }
    arm() {
        window.clearTimeout(this.timer);
        if (this.textContent?.trim() === "" || this.getAttribute("kind") === "error" || this.reconnecting)
            return;
        this.timer = window.setTimeout(() => this.dismiss(), DISMISS_MS);
    }
    dismiss() {
        window.clearTimeout(this.timer);
        this.setAttribute("leaving", "");
        this.timer = window.setTimeout(() => {
            this.textContent = "";
            this.removeAttribute("leaving");
        }, FADE_MS);
    }
}
customElements.define("flash-toast", FlashToast);
export {};
