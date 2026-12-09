// <graph-canvas scale snap straight fan-out arrows hover-focus nooverlap badges boundary legend focus divider>:
// pan, zoom (wheel, pinch, [data-zoom]) about the cursor, fit, shift+drag marquee, hover focus, "focus" centring,
// <svg data-edges> re-path (a text[data-edge-label] right after a path rides its middle, clear of other labels;
// fan-gap="px" spaces fanned ends), <svg data-lanes> traffic lanes, and containers: a graph-node[members] (ids)
// with pad="top right bottom left" and min-w is kept wrapped around the cards it names. Cards, notes and lines
// live in a [data-world] child that one transform moves; "selected"/"lit" on nodes, "data-lit" on paths and lanes;
// fires "selection-changed" (detail.ids). Look attributes follow [data-look] inputs (a checkbox, or radios valued 1/0), kept in localStorage.
const [MIN, MAX, MARGIN, CARD_W, CARD_H, FAN_GAP, FLOOR] = [0.3, 2.5, 24, 220, 124, 14, 0.05];
const TEXT = "input, textarea, select, [contenteditable]";
const LOOKS = ["snap", "straight", "fan-out", "arrows", "hover-focus", "nooverlap", "badges", "boundary", "legend"];

type Box = { x: number; y: number; w: number; h: number };
type Side = "l" | "r" | "t" | "b";
type End = { path: SVGPathElement; id: string; box: Box; side: Side; toward: number; offset: number };
type Pt = [number, number];

const NORMAL: Record<Side, Pt> = { l: [-1, 0], r: [1, 0], t: [0, -1], b: [0, 1] };
const OPPOSITE: Record<Side, Side> = { l: "r", r: "l", t: "b", b: "t" };
const clamp = (s: number, min = MIN): number => Math.min(MAX, Math.max(min, s));
const num = (el: Element, name: string): number => Number(el.getAttribute(name)) || 0;
const idOf = (el: Element): string => el.getAttribute("node-id") ?? "";
const across = (s: Side): boolean => s === "l" || s === "r";
const touches = (a: Box, b: Box): boolean => a.x < b.x + b.w && b.x < a.x + a.w && a.y < b.y + b.h && b.y < a.y + a.h;

// Storage can throw (private mode, blocked site data); the look then lasts
// until the next page load.
const stored = (key: string): string | null => { try { return localStorage.getItem(`graph.${key}`); } catch { return null; } };
const store = (key: string, v: string): void => { try { localStorage.setItem(`graph.${key}`, v); } catch { /* not kept */ } };
// The camera [px, py, s] showing world box b whole and centred on a vw x vh screen, right/bottom
// px kept clear (controls, legends); s within FLOOR..max (at FLOOR: from the top left).
export const fitView = (b: Box, vw: number, vh: number, max: number, right = 0, bottom = 0): [number, number, number] => {
  const [w, h] = [vw - 2 * MARGIN - right, vh - 2 * MARGIN - bottom];
  const s = Math.max(FLOOR, Math.min(max, w / (b.w || 1), h / (b.h || 1)));
  return [MARGIN + Math.max((w - b.w * s) / 2, 0) - b.x * s, MARGIN + Math.max((h - b.h * s) / 2, 0) - b.y * s, s];
};

class GraphCanvas extends HTMLElement {
  private s = 1;
  private px = 0;
  private py = 0;
  private floor = MIN; // the zoom-out limit: down to the last fit
  private touched = false; // panned or zoomed since the last fit: no refit on its own
  private pointers = new Map<number, Pt>();
  private pan: Pt | null = null;
  // Where the last pan began, and whether it moved past 3 px: the click that
  // ends such a pan (a link, a clickable line) is swallowed.
  private panFrom: Pt = [0, 0];
  private moved = false;
  private slop = 3; // 10 for a finger, like a card's
  private marquee: { x: number; y: number; el: HTMLElement } | null = null;
  private pinch: { dist: number; mid: Pt } | null = null;
  private sizing: { box: Element; p: Pt; w: number; h: number; was: (string | null)[] } | null = null;
  private frame = 0;
  private grid = Object.assign(document.createElement("div"), { className: "graph-grid" });
  private gridAt = [0, 0, 0, 0, 0]; // scale and world rect of the grid
  private labels = new WeakMap<Element, SVGTextElement>();
  private observer = new MutationObserver((rs) => { // repath's own SVG writes (label x/y, lane text) must not run it again, or it never stops
    if (rs.every((r) => r.target instanceof SVGElement)) return;
    cancelAnimationFrame(this.frame); this.frame = requestAnimationFrame(() => this.repath());
  });
  private sizer = new ResizeObserver(() => !this.touched && this.fit()); // the canvas may connect before layout sizes it: fit when it has one
  // Listeners are arrow fields, so wire(false) removes the same functions.
  private wire(on: boolean): void {
    const pairs: [EventTarget, string, (e: never) => void][] = [
      [this, "pointerdown", this.onDown], [this, "mousedown", this.onMouseDown], [this, "wheel", this.onWheel], [this, "click", this.onClick], [this, "node-held", this.onHeld],
      [this, "change", this.onChange], [this, "focusout", this.onFocusOut], [this, "pointerover", this.onOver], [this, "pointerleave", this.onOver],
      [window, "pointermove", this.onMove], [window, "pointerup", this.onUp], [window, "pointercancel", this.onUp],
      [window, "resize", this.onResize], [document, "keydown", this.onKey], [document, "htmx:beforeRequest", this.onRefresh], [document, "htmx:sseBeforeMessage", this.onRefresh],
    ];
    for (const [t, name, fn] of pairs) (on ? t.addEventListener : t.removeEventListener).call(t, name, fn as EventListener, { passive: false });
    for (const name of ["click", "auxclick"]) (on ? this.addEventListener : this.removeEventListener).call(this, name, this.swallow as EventListener, true);
  }
  connectedCallback(): void {
    for (const look of LOOKS) if (stored(look) !== null) this.toggleAttribute(look, stored(look) === "1");
    this.querySelectorAll<HTMLInputElement>("input[data-look]").forEach((i) => {
      i.checked = this.hasAttribute(i.dataset.look ?? "") === (i.type !== "radio" || i.value === "1");
    });
    this.querySelector(":scope > [data-world]")?.prepend(this.grid);
    this.wire(true); this.sizer.observe(this);
    this.observer.observe(this, { subtree: true, childList: true, attributes: true, attributeFilter: ["x", "y", "w", "h", "user-w", "user-h"] });
    this.repath();
    // A swap in the parent (timer, note) adds this beside the old canvas: keep its camera, or refit
    // if untouched and the cards changed, once it is gone (they share the height). A new page fits.
    const old = [...(this.parentElement?.children ?? [])].find((c): c is GraphCanvas => c !== this && c instanceof GraphCanvas);
    const refit = !old || (!old.touched && old.ids() !== this.ids());
    if (old) { [this.px, this.py, this.s, this.floor, this.touched] = [old.px, old.py, old.s, old.floor, old.touched]; requestAnimationFrame(() => (refit ? this.fit() : this.apply())); } else this.fit();
    const focus = this.getAttribute("focus");
    if (focus) this.centre(focus);
  }
  disconnectedCallback(): void {
    this.observer.disconnect(); this.sizer.disconnect();
    cancelAnimationFrame(this.frame);
    this.wire(false);
  }
  private onResize = (): void => (this.touched ? this.apply() : this.fit());
  // The page refreshes #graph (timer or stream); skip one while someone types in a note, a dropped stream one is fetched (main.js) once the note loses focus.
  private stale = false; private onRefresh = (e: Event): void => {
    if ((e.target as Element | null)?.id === "graph" && this.querySelector("textarea:focus")) { e.preventDefault(); this.stale ||= e.type === "htmx:sseBeforeMessage"; }
  };
  private onFocusOut = (): void => void setTimeout(() => this.stale && !this.querySelector("textarea:focus") && ((this.stale = false), document.dispatchEvent(new Event("graph-stale"))));
  private nodes = (): HTMLElement[] => [...this.querySelectorAll<HTMLElement>(":scope > [data-world] > graph-node")];
  private cards = (): HTMLElement[] => this.nodes().filter((n) => !idOf(n).startsWith("note:"));
  private ids = (): string => this.cards().map(idOf).join(" ");
  private node = (id: string): HTMLElement | null => this.querySelector<HTMLElement>(`graph-node[node-id="${CSS.escape(id)}"]`);
  private paths = (): SVGPathElement[] => [...this.querySelectorAll<SVGPathElement>("svg[data-edges] path[data-from]")];
  private local(e: { clientX: number; clientY: number }): Pt {
    const r = this.getBoundingClientRect();
    return [e.clientX - r.left, e.clientY - r.top];
  }
  // The card a sub-tile belongs to (a card is its own).
  private top(el: Element): Element {
    while (el.parentElement?.closest("graph-node")) el = el.parentElement.closest("graph-node") as Element;
    return el;
  }
  // World box: a card's own x/y/w/h; a sub-tile measured inside its card.
  private box(el: Element): Box {
    const top = this.top(el);
    const t = { x: num(top, "x"), y: num(top, "y"), w: num(top, "w"), h: num(top, "h") };
    if (top === el) return t;
    const [r, tr] = [el.getBoundingClientRect(), top.getBoundingClientRect()];
    const k = tr.width / (t.w || 1) || 1;
    return { x: t.x + (r.left - tr.left) / k, y: t.y + (r.top - tr.top) / k, w: r.width / k, h: r.height / k };
  }
  // The cards' extent (notes left out, as v0 did); with edges, lines and labels too (0 x 0: undrawn).
  private bounds(edges = false): Box | null {
    const boxes = this.cards().map((n) => this.box(n));
    for (const el of edges ? this.querySelectorAll<SVGGraphicsElement>("svg[data-edges] path[data-from], svg text") : []) {
      const r = el.getBBox();
      if (r.width || r.height) boxes.push({ x: r.x, y: r.y, w: r.width, h: r.height });
    }
    if (boxes.length === 0) return null;
    const x = Math.min(...boxes.map((b) => b.x));
    const y = Math.min(...boxes.map((b) => b.y));
    return { x, y, w: Math.max(...boxes.map((b) => b.x + b.w)) - x, h: Math.max(...boxes.map((b) => b.y + b.h)) - y };
  }
  // A solid chunk of the content (a card's worth plus 80 px, or all of it
  // when smaller) stays on screen whichever way it pans.
  private apply(): void {
    const b = this.bounds();
    if (b) {
      const [kx, ky] = [Math.min(b.w * this.s, CARD_W * this.s + 80), Math.min(b.h * this.s, CARD_H * this.s + 80)];
      this.px = Math.max(Math.min(this.px, this.clientWidth - kx - b.x * this.s), kx - (b.x + b.w) * this.s);
      this.py = Math.max(Math.min(this.py, this.clientHeight - ky - b.y * this.s), ky - (b.y + b.h) * this.s);
    }
    // One transform on one layer moves every card and line. The dot grid lives in it too, a rect of three screens
    // (22-snapped, world units) laid out again only when the view leaves it or the zoom changes: a pan step repaints nothing.
    const w = this.querySelector<HTMLElement>(":scope > [data-world]");
    if (!w) return;
    w.style.transform = `translate(${this.px}px, ${this.py}px) scale(${this.s})`;
    const [vw, vh, vx, vy] = [this.clientWidth / this.s, this.clientHeight / this.s, -this.px / this.s, -this.py / this.s];
    const [gs, gx, gy, gw, gh] = this.gridAt;
    if (gs === this.s && vx >= gx && vy >= gy && vx + vw <= gx + gw && vy + vh <= gy + gh) return;
    const q = (v: number): number => Math.floor(v / 22) * 22;
    this.gridAt = [this.s, q(vx - vw), q(vy - vh), q(3 * vw) + 22, q(3 * vh) + 22];
    const [, x, y, gw2, gh2] = this.gridAt;
    Object.assign(this.grid.style, { left: `${x}px`, top: `${y}px`, width: `${gw2}px`, height: `${gh2}px` });
    this.grid.style.setProperty("--s", String(this.s));
  }
  // The whole graph, clear of the controls and legends; zooming out then goes as far as this.
  private fit(): void {
    const max = clamp(Number(this.getAttribute("scale")) || 0.8);
    const b = this.clientWidth && this.clientHeight ? this.bounds(true) : null; // no size yet: the sizer fits once there is one
    const ctrl = this.querySelector<HTMLElement>("[data-zoom]")?.parentElement;
    const legends = [...this.querySelectorAll<HTMLElement>(".graph-legend, [data-legend]")].filter((l) => l.offsetParent);
    const bottom = Math.max(0, ...legends.map((l) => this.clientHeight - l.offsetTop));
    [this.px, this.py, this.s] = b ? fitView(b, this.clientWidth, this.clientHeight, max, ctrl ? this.clientWidth - ctrl.offsetLeft : 0, bottom) : [this.px, this.py, max];
    [this.floor, this.touched] = [Math.min(MIN, this.s), false];
    this.apply();
  }
  private zoomAt([cx, cy]: Pt, factor: number): void {
    const s = clamp(this.s * factor, this.floor);
    this.touched = true;
    [this.px, this.py] = [cx - ((cx - this.px) * s) / this.s, cy - ((cy - this.py) * s) / this.s];
    this.s = s;
    this.apply();
  }
  private centre(id: string): void {
    const n = this.node(id);
    if (!n) return;
    const b = this.box(n);
    [this.px, this.py] = [this.clientWidth / 2 - (b.x + b.w / 2) * this.s, this.clientHeight / 2 - (b.y + b.h / 2) * this.s];
    this.apply();
    this.light(this.top(n));
  }
  private fingers(): { dist: number; mid: Pt } {
    const [a, b] = [...this.pointers.values()];
    return { dist: Math.hypot(a[0] - b[0], a[1] - b[1]), mid: [(a[0] + b[0]) / 2, (a[1] + b[1]) / 2] };
  }
  // Empty canvas: drag pans (and drops the selection; a finger on a card pans too, keeping it); shift (no touch)
  // marquees, on a note or box too. A second finger: pinch. Cards drag
  // themselves; controls, links and the View panel keep their press.
  private onDown = (e: PointerEvent): void => {
    const p = this.local(e);
    this.pointers.set(e.pointerId, p);
    if (this.pointers.size === 2) {
      this.pinch = this.fingers();
      this.pan = null;
      const z = this.sizing; // a pinch drops the resize preview: the box goes back to its saved size
      if (z) ["user-w", "user-h"].forEach((k, i) => (z.was[i] === null ? z.box.removeAttribute(k) : z.box.setAttribute(k, z.was[i]!)));
      this.sizing = null;
      window.dispatchEvent(new Event("graph-pinch"));
      return this.endMarquee();
    }
    const t = e.target as Element;
    this.moved = false;
    this.panFrom = p;
    this.slop = e.pointerType === "touch" ? 10 : 3;
    if (e.button === 1) { // middle button pans from anywhere, cards included; text fields keep their native click
      if (t.closest(TEXT)) return;
      e.preventDefault();
      return void (this.pan = [p[0] - this.px, p[1] - this.py]);
    }
    const box = t.closest("[data-resize]")?.parentElement;
    if (box && e.button === 0) return void (this.sizing = { box, p, w: num(box, "w"), h: num(box, "h"), was: ["user-w", "user-h"].map((k) => box.getAttribute(k)) });
    if (e.button !== 0 || this.pointers.size > 2 || t.closest(e.pointerType === "touch" ? "button, input, label, select, textarea, [data-zoom], [popover]" : "a, button, input, label, select, textarea, [data-zoom], [popover]")) return;
    const card = t.closest("graph-node");
    const note = card !== null && idOf(this.top(card)).startsWith("note:");
    if (e.shiftKey && e.pointerType !== "touch" && (!card || note)) {
      const el = document.createElement("div");
      el.setAttribute("data-marquee", "");
      this.append(el);
      this.marquee = { x: p[0], y: p[1], el };
      this.lasso(p);
    } else if (!card || e.pointerType === "touch") {
      this.pan = [p[0] - this.px, p[1] - this.py];
      if (!card) this.select(new Set());
    }
  };
  // A card held under a finger is picked up: that finger stops panning.
  private onHeld = (): void => { this.pan = null; this.moved = false; };
  // Firefox starts autoscroll on a middle mousedown unless it is cancelled.
  private onMouseDown = (e: MouseEvent): void => {
    if (e.button === 1 && !(e.target as Element).closest(TEXT)) e.preventDefault();
  };
  // The click (or middle click) that ends a pan which moved is not a click.
  private swallow = (e: Event): void => {
    if (!this.moved) return;
    this.moved = false;
    e.preventDefault();
    e.stopPropagation();
  };
  private onMove = (e: PointerEvent): void => {
    if (!this.pointers.has(e.pointerId)) return;
    const p = this.local(e);
    this.pointers.set(e.pointerId, p);
    if (this.pinch && this.pointers.size === 2) {
      const now = this.fingers();
      this.px += now.mid[0] - this.pinch.mid[0];
      this.py += now.mid[1] - this.pinch.mid[1];
      this.zoomAt(now.mid, now.dist / (this.pinch.dist || 1));
      this.pinch = now;
      this.moved = this.touched = true;
    } else if (this.pan) {
      if (Math.hypot(p[0] - this.panFrom[0], p[1] - this.panFrom[1]) >= this.slop) this.moved = this.touched = true;
      this.px = p[0] - this.pan[0];
      this.py = p[1] - this.pan[1];
      this.apply();
    } else if (this.marquee) this.lasso(p);
    const z = this.sizing; // a box's corner: its hand-set size, a floor its cards still push past
    if (z) for (const [k, v] of [["user-w", z.w + (p[0] - z.p[0]) / this.s], ["user-h", z.h + (p[1] - z.p[1]) / this.s]] as const) z.box.setAttribute(k, String(Math.round(Math.max(v, 120))));
  };
  private onUp = (e: PointerEvent): void => {
    if (!this.pointers.has(e.pointerId)) return;
    this.pointers.delete(e.pointerId);
    if (this.pointers.size < 2) this.pinch = null;
    this.pan = null;
    this.endMarquee();
    const box = this.sizing?.box;
    this.sizing = null;
    if (!box?.hasAttribute("user-w")) return;
    for (const k of ["w", "h"]) box.querySelector<HTMLInputElement>(`:scope > input[name=${k}]`)!.value = box.getAttribute(`user-${k}`) ?? "";
    box.dispatchEvent(new CustomEvent("node-moved", { bubbles: true }));
  };
  // Draws the rectangle and selects, live, every card and note it touches
  // (intersect, not contain), measured in world units.
  private lasso([x1, y1]: Pt): void {
    const m = this.marquee;
    if (!m) return;
    const [x, y, w, h] = [Math.min(x1, m.x), Math.min(y1, m.y), Math.abs(x1 - m.x), Math.abs(y1 - m.y)];
    m.el.style.cssText = `left:${x}px;top:${y}px;width:${w}px;height:${h}px`;
    const r = { x: (x - this.px) / this.s, y: (y - this.py) / this.s, w: w / this.s, h: h / this.s };
    this.select(new Set(this.nodes().filter((n) => touches(this.box(n), r)).map(idOf)));
  }
  private endMarquee(): void {
    this.marquee?.el.remove();
    this.marquee = null;
  }
  // Fires only when the set really changed.
  private select(ids: Set<string>): void {
    const was = this.nodes().filter((n) => n.hasAttribute("selected")).map(idOf);
    for (const n of this.nodes()) n.toggleAttribute("selected", ids.has(idOf(n)));
    if (was.length === ids.size && was.every((id) => ids.has(id))) return;
    this.dispatchEvent(new CustomEvent("selection-changed", { bubbles: true, detail: { ids: [...ids] } }));
  }
  // ctrl/meta (trackpad pinch) zooms smoothly, a mouse notch (lines, or a
  // whole ±100) zooms 1.1×, anything else is a two-finger scroll: pan. The
  // View panel scrolls itself.
  private onWheel = (e: WheelEvent): void => {
    if ((e.target as Element).closest("[popover]")) return;
    e.preventDefault();
    if (e.ctrlKey || e.metaKey) return this.zoomAt(this.local(e), Math.exp(-Math.max(-20, Math.min(20, e.deltaY)) * 0.01));
    if (e.deltaMode !== 0 || (e.deltaX === 0 && Math.abs(e.deltaY) >= 100 && Number.isInteger(e.deltaY))) {
      return this.zoomAt(this.local(e), e.deltaY < 0 ? 1.1 : 1 / 1.1);
    }
    this.px -= e.deltaX;
    this.py -= e.deltaY;
    this.touched = true;
    this.apply();
  };
  private onClick = (e: Event): void => {
    const zoom = (e.target as Element).closest<HTMLElement>("[data-zoom]")?.dataset.zoom;
    if (zoom === "fit") this.fit();
    else if (zoom) this.zoomAt([this.clientWidth / 2, this.clientHeight / 2], zoom === "in" ? 1.2 : 1 / 1.2);
  };
  private onChange = (e: Event): void => {
    const input = e.target as HTMLInputElement;
    const look = input.dataset.look ?? "";
    if (!LOOKS.includes(look)) return;
    const on = input.type === "radio" ? input.value === "1" : input.checked;
    this.toggleAttribute(look, on);
    store(look, on ? "1" : "0");
    if (look === "hover-focus") this.light(null);
    this.repath();
  };
  private onKey = (e: KeyboardEvent): void => {
    if (e.key === "Escape") { this.select(new Set()); this.light(null); }
  };
  // Also runs on pointerleave (target = the canvas: nothing lit). Hover
  // focus is a look (hover-focus) and off while anything is being dragged.
  private onOver = (e: PointerEvent): void => {
    if (!this.hasAttribute("hover-focus") || this.pan || this.marquee || this.querySelector("graph-node[dragging]")) return;
    const n = e.type === "pointerleave" ? null : (e.target as Element).closest("graph-node:not([members])");
    this.light(n && this.top(n));
  };
  // Lights a card, its edges, their lanes and far ends; CSS dims the rest.
  private light(n: Element | null): void {
    this.toggleAttribute("focusing", n !== null);
    const family = (el: Element): string[] => [el, ...el.querySelectorAll("graph-node")].map(idOf);
    const own = new Set(n ? family(n) : []);
    const lit = new Set(own);
    const edges = [...this.paths(), ...this.querySelectorAll<SVGGElement>("svg[data-lanes] g[data-from]")];
    for (const p of edges) {
      const [from, to] = [p.dataset.from ?? "", p.dataset.to ?? ""];
      const on = own.has(from) || own.has(to);
      p.toggleAttribute("data-lit", on);
      if (p.nextElementSibling?.matches("[data-edge-core]")) p.nextElementSibling.toggleAttribute("data-lit", on);
      if (on) lit.add(from).add(to);
    }
    for (const top of this.nodes()) top.toggleAttribute("lit", family(top).some((id) => lit.has(id)));
  }
  // Anchor side by run direction; with fan-out, ends on one side of one
  // card spread along it (14 px apart, within 60 % of the side) in the
  // order of their far ends. Cubic (control max(centre run/2, 60)) or
  // straight. Lanes follow their edges.
  private repath(): void {
    this.wrap();
    const ends: End[] = [];
    for (const path of this.paths()) {
      const [fromId, toId] = [path.dataset.from ?? "", path.dataset.to ?? ""];
      const [from, to] = [this.node(fromId), this.node(toId)];
      if (!from || !to) continue;
      const [a, b] = [this.box(from), this.box(to)];
      const dx = b.x + b.w / 2 - (a.x + a.w / 2);
      const dy = b.y + b.h / 2 - (a.y + a.h / 2);
      const side: Side = Math.abs(dx) >= Math.abs(dy) ? (dx > 0 ? "r" : "l") : dy > 0 ? "b" : "t";
      const far = (o: Box): number => (across(side) ? o.y + o.h / 2 : o.x + o.w / 2);
      ends.push({ path, id: fromId, box: a, side, toward: far(b), offset: 0 });
      ends.push({ path, id: toId, box: b, side: OPPOSITE[side], toward: far(a), offset: 0 });
    }
    if (this.hasAttribute("fan-out")) {
      const groups = new Map<string, End[]>();
      for (const e of ends) groups.set(`${e.id} ${e.side}`, [...(groups.get(`${e.id} ${e.side}`) ?? []), e]);
      for (const g of groups.values()) {
        if (g.length < 2) continue;
        g.sort((p, q) => p.toward - q.toward);
        const span = Math.min((num(this, "fan-gap") || FAN_GAP) * (g.length - 1), 0.6 * (across(g[0].side) ? g[0].box.h : g[0].box.w));
        g.forEach((e, i) => (e.offset = -span / 2 + (i * span) / (g.length - 1)));
      }
    }
    for (let i = 0; i < ends.length; i += 2) this.draw(ends[i], ends[i + 1]);
    // A label rides its path's middle, stepped up or down until it clears
    // the labels already placed.
    const placed: Box[] = [];
    for (const p of this.paths()) {
      // Up to the next edge: a pipe's core and a clickable line's hit path
      // follow the edge's d; the label is the text among them.
      let label: SVGTextElement | null = this.labels.get(p) ?? null;
      for (let sib = p.nextElementSibling; sib && !sib.matches("[data-from], [data-moved]"); sib = sib.nextElementSibling) {
        if (sib.matches("[data-edge-core], [data-edge-hit]")) sib.setAttribute("d", p.getAttribute("d") ?? "");
        else if (sib instanceof SVGTextElement && sib.matches("[data-edge-label]")) label = sib;
      }
      if (!label) continue;
      // Labels move to the end of the svg once, so no later line covers them.
      if (!this.labels.has(p)) {
        this.labels.set(p, label);
        label.setAttribute("data-moved", ""); // the last path's walk must not claim it
        label.parentNode?.appendChild(label);
      }
      const m = p.getPointAtLength(p.getTotalLength() / 2);
      label.setAttribute("x", String(m.x));
      let r: Box = { x: 0, y: 0, w: 0, h: 0 };
      for (const dy of [0, 16, -16, 32, -32, 48, -48]) {
        label.setAttribute("y", String(m.y + 4 + dy));
        const bb = label.getBBox();
        r = { x: bb.x, y: bb.y, w: bb.width, h: bb.height };
        if (!placed.some((q) => touches(q, r))) break;
      }
      placed.push(r);
      this.backing(label, r);
    }
    this.lanes();
  }
  // The solid backing behind a label, so no line shows between its words: a rect on the label's box, 8 % wider and 20 % taller each side (an SVG filter did this once, per label, on every redraw).
  private backing(label: SVGTextElement, r: Box): void {
    let bg = label.previousElementSibling;
    if (!bg?.matches("rect[data-edge-label-bg]")) {
      bg = document.createElementNS("http://www.w3.org/2000/svg", "rect");
      bg.setAttribute("data-edge-label-bg", "");
      label.before(bg);
    }
    for (const [k, v] of Object.entries({ x: r.x - r.w * 0.08, y: r.y - r.h * 0.2, width: r.w * 1.16, height: r.h * 1.4 })) bg.setAttribute(k, String(v));
  }
  // Each container to its cards' extent plus its pad, no narrower than
  // min-w. Only changed values are written: the observer re-runs repath.
  private wrap(): void {
    for (const c of this.querySelectorAll(":scope > [data-world] > graph-node[members]")) {
      const bs = (c.getAttribute("members") ?? "").split(" ").map((id) => this.node(id)).filter((n): n is HTMLElement => n !== null).map((n) => this.box(n));
      if (bs.length === 0) continue;
      const [t, r, b, l] = (c.getAttribute("pad") ?? "").split(" ").map(Number);
      // The box keeps its corner; a card past its left or top edge pushes it out.
      const x = Math.min(num(c, "x"), Math.min(...bs.map((q) => q.x)) - (l || 0));
      const y = Math.min(num(c, "y"), Math.min(...bs.map((q) => q.y)) - (t || 0));
      const w = Math.max(Math.max(...bs.map((q) => q.x + q.w)) + (r || 0) - x, num(c, "min-w"), num(c, "user-w"));
      const h = Math.max(Math.max(...bs.map((q) => q.y + q.h)) + (b || 0) - y, num(c, "user-h"));
      for (const [k, v] of [["x", x], ["y", y], ["w", w], ["h", h]] as const) {
        if (num(c, k) !== Math.round(v)) c.setAttribute(k, String(Math.round(v)));
      }
    }
  }
  private draw(a: End, b: End): void {
    const [[ax, ay], [bx, by]] = [this.anchor(a), this.anchor(b)];
    if (this.hasAttribute("straight")) return a.path.setAttribute("d", `M${ax},${ay} L${bx},${by}`);
    const mid = (e: End): number => (across(a.side) ? e.box.x + e.box.w / 2 : e.box.y + e.box.h / 2);
    const c = Math.max(Math.abs(mid(b) - mid(a)) / 2, 60);
    const [[anx, any], [bnx, bny]] = [NORMAL[a.side], NORMAL[b.side]];
    a.path.setAttribute("d", `M${ax},${ay} C${ax + anx * c},${ay + any * c} ${bx + bnx * c},${by + bny * c} ${bx},${by}`);
  }
  // Middle of the side, moved along it by the fan-out offset.
  private anchor({ box: { x, y, w, h }, side, offset }: End): Pt {
    const [nx, ny] = NORMAL[side];
    return [x + (w * (1 + nx)) / 2 + (ny ? offset : 0), y + (h * (1 + ny)) / 2 + (nx ? offset : 0)];
  }
  // A lane is a copy of the edge it rides (either direction), stroke and
  // all, pushed 4 px to its side of it; the rate label sits 14 px out at
  // the middle with an arrow the way the bytes go. No drawn edge: no lane.
  private lanes(): void {
    const edges = new Map(this.paths().map((p) => [`${p.dataset.from} ${p.dataset.to}`, p]));
    for (const g of this.querySelectorAll<SVGGElement>("svg[data-lanes] g[data-from]")) {
      const fwd = edges.get(`${g.dataset.from} ${g.dataset.to}`);
      const base = fwd ?? edges.get(`${g.dataset.to} ${g.dataset.from}`);
      const [lane, label, arrow] = [g.querySelector("path"), g.querySelector("text"), g.querySelector("tspan")];
      g.toggleAttribute("hidden", !base);
      if (!base || !lane || !label || !arrow) continue;
      const side = fwd ? 1 : -1;
      const len = base.getTotalLength();
      const [p0, p1, mid] = [base.getPointAtLength(0), base.getPointAtLength(len), base.getPointAtLength(len / 2)];
      const d = Math.hypot(p1.x - p0.x, p1.y - p0.y) || 1;
      const [nx, ny] = [(-(p1.y - p0.y) / d) * side, ((p1.x - p0.x) / d) * side];
      for (const a of ["d", "stroke", "stroke-opacity"]) lane.setAttribute(a, base.getAttribute(a) ?? "");
      lane.setAttribute("transform", `translate(${nx * 4},${ny * 4})`);
      label.setAttribute("x", String(mid.x + nx * 14));
      label.setAttribute("y", String(mid.y + ny * 14 + 3));
      arrow.textContent = fwd ? "→ " : "← ";
      g.toggleAttribute("data-rev", !fwd);
    }
  }
}

customElements.define("graph-canvas", GraphCanvas);
