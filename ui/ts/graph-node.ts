// <graph-node node-id x y w h [system] [static]> places one card from
// x/y/w/h (CSS vars). Drag: slop, 22 px grid under a "snap" canvas,
// "system" cards stay left of the canvas "divider" and the rest right,
// a lone drop on a "nooverlap" canvas is nudged off other cards (notes and
// boxes don't count); then it writes its hidden x/y inputs and fires a
// bubbling "node-moved". A "selected" card drags every selected card, each
// fires its own; a container ([members]) drags its cards. Static sub-tiles
// ride inside. Touch: a finger on a card pans the canvas until held 450 ms in place, then it drags. Enter or Space on a card's [role=button] body clicks it.
const [GRID, GAP, RINGS, HOLD] = [22, 12, 12, 450];
type Start = [GraphNode, number, number];

class GraphNode extends HTMLElement {
  static observedAttributes = ["x", "y", "w", "h"];
  private drag: { id: number; sx: number; sy: number; slop: number; scale: number; moved: boolean; touch: boolean; held: boolean; timer: number; start: Start[] } | null = null;
  private swallow = false;
  attributeChangedCallback(): void {
    if (this.hasAttribute("x")) this.style.setProperty("--x", `${this.num("x")}px`);
    if (this.hasAttribute("y")) this.style.setProperty("--y", `${this.num("y")}px`);
    if (this.hasAttribute("w")) this.style.width = `${this.num("w")}px`;
    if (this.hasAttribute("h")) this.style.height = `${this.num("h")}px`;
  }
  connectedCallback(): void {
    this.attributeChangedCallback();
    this.addEventListener("pointerdown", this.onDown);
    this.addEventListener("click", this.onClick, true);
    this.addEventListener("dragstart", this.onNativeDrag);
    this.addEventListener("keydown", this.onKey);
    this.addEventListener("contextmenu", this.onMenu);
  }
  disconnectedCallback(): void {
    this.end();
    this.removeEventListener("pointerdown", this.onDown);
    this.removeEventListener("click", this.onClick, true);
    this.removeEventListener("dragstart", this.onNativeDrag);
    this.removeEventListener("keydown", this.onKey);
    this.removeEventListener("contextmenu", this.onMenu);
  }
  private num = (name: string): number => Number(this.getAttribute(name)) || 0;
  private members = (): GraphNode[] => (this.getAttribute("members") ?? "").split(" ").filter(Boolean)
    .map((id) => this.canvas()?.querySelector(`:scope > [data-world] > graph-node[node-id="${CSS.escape(id)}"]`)).filter((n): n is GraphNode => n instanceof GraphNode);
  private canvas = (): Element | null => this.closest("graph-canvas");
  // Links and images inside a card must not start a native drag.
  private onNativeDrag = (e: Event): void => e.preventDefault();
  // A sub-tile's own graph-node answers its key; its card's lets it pass.
  private onKey = (e: KeyboardEvent): void => {
    const t = e.target as HTMLElement;
    if ((e.key !== "Enter" && e.key !== " ") || t.getAttribute("role") !== "button" || t.closest("graph-node") !== this) return;
    e.preventDefault();
    t.click();
  };
  // The click that ends a drag never reaches the card's hx-get or <a>.
  private onClick = (e: Event): void => {
    if (!this.swallow) return;
    this.swallow = false;
    e.preventDefault();
    e.stopImmediatePropagation();
  };
  // A sub-tile (static) lets the press bubble to its card, which drags.
  private onDown = (e: PointerEvent): void => {
    this.swallow = false;
    const canvas = this.canvas();
    if (e.button !== 0 || e.shiftKey || this.hasAttribute("static") || this.drag || !this.parentElement?.matches("graph-canvas > [data-world]") || (e.target as Element).closest("[data-resize]")) return;
    const picked = this.hasAttribute("selected") && canvas
      ? [...canvas.querySelectorAll<GraphNode>(":scope > [data-world] > graph-node[selected]:not([static])")]
      : [this];
    const group = [...new Set(picked.flatMap((n) => [n, ...n.members()]))];
    const touch = e.pointerType === "touch";
    if (touch && (e.target as Element).closest("button, input, label, select, textarea, [popover]")) return;
    this.drag = {
      id: e.pointerId, sx: e.clientX, sy: e.clientY, moved: false, touch, held: !touch,
      timer: touch ? window.setTimeout(this.onHold, HOLD) : 0,
      slop: e.pointerType === "touch" ? 10 : 3,
      scale: this.getBoundingClientRect().width / (this.offsetWidth || 1) || 1,
      start: group.map((n): Start => [n, n.num("x"), n.num("y")]),
    };
    this.wire(true);
  };
  // A long press on a card must not open the browser menu or select text.
  private onMenu = (e: Event): void => {
    if ((e as PointerEvent).pointerType === "touch" && !(e.target as Element).closest("input, textarea, select, [contenteditable]")) e.preventDefault();
  };
  // Held still: the card is picked up and the canvas lets go of this finger.
  private onHold = (): void => {
    if (!this.drag) return;
    this.drag.held = true;
    navigator.vibrate?.(10);
    this.dispatchEvent(new CustomEvent("node-held", { bubbles: true }));
  };
  private wire(on: boolean): void {
    const pairs: [string, (e: PointerEvent) => void][] = [
      ["pointermove", this.onMove], ["pointerup", this.onUp], ["pointercancel", this.onCancel], ["pointerdown", this.onSecond], ["graph-pinch", this.onCancel],
    ];
    for (const [name, fn] of pairs) (on ? window.addEventListener : window.removeEventListener).call(window, name, fn as EventListener);
  }
  private onMove = (e: PointerEvent): void => {
    const d = this.drag;
    if (!d || e.pointerId !== d.id) return;
    const [dx, dy] = [e.clientX - d.sx, e.clientY - d.sy];
    if (!d.moved && Math.hypot(dx, dy) < d.slop) return;
    if (!d.held) return this.end(); // moved before the hold: the canvas pans
    d.moved = true;
    this.setAttribute("dragging", "");
    for (const [n, x, y] of d.start) n.moveTo(x + dx / d.scale, y + dy / d.scale);
  };
  private onUp = (e: PointerEvent): void => {
    const d = this.drag;
    if (!d || e.pointerId !== d.id) return;
    this.end();
    if (d.touch && d.held) this.swallow = true; // a hold, even without a drag, is not a tap
    if (!d.moved) return;
    this.swallow = true;
    if (d.start.length === 1 && this.canvas()?.hasAttribute("nooverlap")) this.nudge();
    for (const [n] of d.start) n.commit();
    // A card pushed past its box's edge grew the box: save its corner too, once re-wrapped.
    const moved = new Set(d.start.map(([n]) => n.getAttribute("node-id")));
    const boxes = [...(this.canvas()?.querySelectorAll(":scope > [data-world] > graph-node[members]") ?? [])]
      .filter((b): b is GraphNode => b instanceof GraphNode && !moved.has(b.getAttribute("node-id")) && b.members().some((m) => moved.has(m.getAttribute("node-id"))));
    if (boxes.length > 0) queueMicrotask(() => requestAnimationFrame(() => boxes.forEach((b) => b.commit())));
  };
  // A second finger means a pinch: put the cards back, the canvas zooms.
  private onSecond = (e: PointerEvent): void => void (this.drag && e.pointerId !== this.drag.id && this.onCancel());
  private onCancel = (): void => {
    const start = this.drag?.moved ? this.drag.start : [];
    this.end();
    for (const [n, x, y] of start) n.moveTo(x, y);
  };
  private end(): void {
    clearTimeout(this.drag?.timer);
    this.drag = null;
    this.removeAttribute("dragging");
    this.wire(false);
  }
  private moveTo(x: number, y: number): void {
    if (this.canvas()?.hasAttribute("snap")) [x, y] = [Math.round(x / GRID) * GRID, Math.round(y / GRID) * GRID];
    const wall = this.canvas()?.getAttribute("divider");
    if (wall) x = this.hasAttribute("system") ? Math.min(x, Number(wall) - this.num("w")) : Math.max(x, Number(wall));
    this.setAttribute("x", String(Math.round(x)));
    this.setAttribute("y", String(Math.round(y)));
  }
  // Nearest free spot on rings one grid step apart, up to 12 rings out.
  // ponytail: boxes are w×h only; sub-tiles hang below and may overlap.
  private nudge(): void {
    const [x0, y0] = [this.num("x"), this.num("y")];
    const others = [...(this.parentElement?.children ?? [])].filter(
      (n): n is GraphNode => n instanceof GraphNode && n !== this && !n.hasAttribute("members") && !n.getAttribute("node-id")?.startsWith("note:"),
    );
    for (let r = 0; r <= RINGS; r++) {
      const ring: [number, number][] = [];
      for (let i = -r; i <= r; i++) for (let j = -r; j <= r; j++) if (Math.max(Math.abs(i), Math.abs(j)) === r) ring.push([i * GRID, j * GRID]);
      ring.sort((a, b) => Math.hypot(...a) - Math.hypot(...b));
      for (const [dx, dy] of ring) {
        this.moveTo(x0 + dx, y0 + dy);
        if (!others.some((o) => this.overlaps(o))) return;
      }
    }
    this.moveTo(x0, y0);
  }
  private overlaps(o: GraphNode): boolean {
    const [a, b] = [this, o].map((n) => ({ x: n.num("x"), y: n.num("y"), w: n.num("w"), h: n.num("h") }));
    return a.x < b.x + b.w + GAP && b.x < a.x + a.w + GAP && a.y < b.y + b.h + GAP && b.y < a.y + a.h + GAP;
  }
  private commit(): void {
    for (const k of ["x", "y"]) { const i = this.querySelector<HTMLInputElement>(`:scope > input[name=${k}]`); if (i) i.value = this.getAttribute(k) ?? ""; }
    this.dispatchEvent(new CustomEvent("node-moved", { bubbles: true }));
  }
}

customElements.define("graph-node", GraphNode);
