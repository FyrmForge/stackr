// <flash-toast kind="success|warning|error"> shows one message. The server
// fills it (full page or out-of-band swap); htmx request failures fill it
// here, unless the open drawer took one (defaultPrevented). A click
// dismisses it; anything but an error dismisses itself after 4s (v0's
// timing), fading out over FADE_MS through [leaving].
// Empty = hidden (CSS :empty).
// A background request (an `every` poll) that fails says nothing: it
// retries on its own. Only when polls keep failing for RECONNECT_MS does
// one "Reconnecting..." warning show; the next
// poll that works clears it. A panel restart is a few seconds of 502s.
// A poll gets a time limit (htmx has none): a frozen background tab can leave
// its XHR hanging, and htmx queues the next poll behind it. Timing out counts
// as failing; time spent hidden does not.
const DISMISS_MS = 4000;
const FADE_MS = 500;
const RECONNECT_MS = 10000;
const POLL_TIMEOUT_MS = 15000;
const RECONNECTING = "Reconnecting\u2026";

type ReqDetail = { elt?: Element; requestConfig?: { elt?: Element }; successful?: boolean; timeout?: number };

// background: the request comes from an `every` poll. Polls and `load`
// triggers both start without a user event, so the event can't tell them
// apart; a `load` is drawer content the user just opened, its error shows.
// A poll's element is swapped out by its own answer, so it is remembered at
// request start: afterwards it has no hx-trigger to read, and htmx reports
// on a parent still in the page, with the poll's element in requestConfig.
const polls = new WeakSet<Element>();
function background(d: ReqDetail): boolean {
  const from = d.requestConfig?.elt ?? d.elt;
  if (from && polls.has(from)) return true;
  const t = d.elt?.closest("[hx-trigger]")?.getAttribute("hx-trigger") ?? "";
  return /\bevery\b/.test(t);
}

class FlashToast extends HTMLElement {
  private timer = 0;
  private failingSince = 0;
  private reconnecting = false;

  private onClick = (): void => this.dismiss();

  private onResponseError = (e: Event): void => {
    if (e.defaultPrevented) return;
    const d = (e as CustomEvent<ReqDetail & { xhr: { status: number; statusText: string } }>).detail;
    if (background(d)) {
      // the page's own poll: a 404 is a page this user can no longer see
      const page = d.elt?.getAttribute("hx-target") === "#banners";
      if (![401, 403].includes(d.xhr.status) && !(page && d.xhr.status === 404)) return this.backgroundFailed();
      this.reconnecting = false; // signed out or removed: no retry helps
      return this.show("error", "Access ended. Reload the page.");
    }
    this.show("error", `Request failed: ${d.xhr.status} ${d.xhr.statusText}`.trim());
  };

  private onSendError = (e: Event): void => {
    if (background((e as CustomEvent<ReqDetail>).detail)) return this.backgroundFailed();
    this.show("error", "The server did not answer. Check your connection and try again.");
  };

  private onConfigRequest = (e: Event): void => {
    const d = (e as CustomEvent<ReqDetail>).detail;
    if (background(d)) {
      d.timeout = POLL_TIMEOUT_MS;
      if (d.elt) polls.add(d.elt);
    }
  };

  private onTimeout = (e: Event): void => {
    if (background((e as CustomEvent<ReqDetail>).detail)) this.backgroundFailed();
  };

  private onVisible = (): void => {
    if (document.visibilityState === "visible") this.failingSince = 0;
  };

  private onAfterRequest = (e: Event): void => {
    const d = (e as CustomEvent<ReqDetail>).detail;
    if (!d.successful || !background(d)) return;
    this.failingSince = 0;
    if (this.reconnecting) {
      this.reconnecting = false;
      this.dismiss();
    }
  };

  private backgroundFailed(): void {
    if (document.getElementById("stale-page")?.hidden === false) return; // out of date: polls will not recover
    const now = Date.now();
    if (!this.failingSince) this.failingSince = now;
    if (this.reconnecting || now - this.failingSince < RECONNECT_MS) return;
    this.reconnecting = true;
    this.show("warning", RECONNECTING);
  }

  connectedCallback(): void {
    this.addEventListener("click", this.onClick);
    document.addEventListener("htmx:responseError", this.onResponseError);
    document.addEventListener("htmx:sendError", this.onSendError);
    document.addEventListener("htmx:afterRequest", this.onAfterRequest);
    document.addEventListener("htmx:configRequest", this.onConfigRequest);
    document.addEventListener("htmx:timeout", this.onTimeout);
    document.addEventListener("visibilitychange", this.onVisible);
    this.arm();
  }

  disconnectedCallback(): void {
    window.clearTimeout(this.timer);
    this.removeEventListener("click", this.onClick);
    document.removeEventListener("htmx:responseError", this.onResponseError);
    document.removeEventListener("htmx:sendError", this.onSendError);
    document.removeEventListener("htmx:afterRequest", this.onAfterRequest);
    document.removeEventListener("htmx:configRequest", this.onConfigRequest);
    document.removeEventListener("htmx:timeout", this.onTimeout);
    document.removeEventListener("visibilitychange", this.onVisible);
  }

  private show(kind: string, message: string): void {
    this.removeAttribute("leaving");
    this.setAttribute("kind", kind);
    this.textContent = message;
    this.arm();
  }

  private arm(): void {
    window.clearTimeout(this.timer);
    if (this.textContent?.trim() === "" || this.getAttribute("kind") === "error" || this.reconnecting) return;
    this.timer = window.setTimeout(() => this.dismiss(), DISMISS_MS);
  }

  private dismiss(): void {
    window.clearTimeout(this.timer);
    this.setAttribute("leaving", "");
    this.timer = window.setTimeout(() => {
      this.textContent = "";
      this.removeAttribute("leaving");
    }, FADE_MS);
  }
}

customElements.define("flash-toast", FlashToast);
