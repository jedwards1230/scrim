// Small DOM helpers. Strings always become text nodes, so nothing a person or a
// page wrote can turn into markup. There is no way here to set HTML.

type Child = Node | string | null | undefined | false;
type Attrs = Record<string, string | number | boolean | null | undefined | ((event: Event) => void)>;

/**
 * el("button", { class: "primary", onclick: go }, "Go"). Attributes that are
 * null, undefined or false are left out. `key` names an element so that paint
 * can give it the focus and scroll position of the one it replaces.
 */
export function el<K extends keyof HTMLElementTagNameMap>(tag: K, attrs: Attrs = {}, ...children: Child[]): HTMLElementTagNameMap[K] {
  const node = document.createElement(tag);
  for (const [name, value] of Object.entries(attrs)) {
    if (value === null || value === undefined || value === false) continue;
    if (typeof value === "function") node.addEventListener(name.slice(2), value);
    else if (name === "key") node.dataset.key = String(value);
    else node.setAttribute(name, value === true ? "" : String(value));
  }
  node.append(...children.filter((child) => child !== null && child !== undefined && child !== false));
  return node;
}

const byKey = (root: HTMLElement, key: string) =>
  [...root.querySelectorAll<HTMLElement>("[data-key]")].find((node) => node.dataset.key === key);

// The control that had focus when a repaint disabled it. It gets focus back
// once it is usable again, unless the person has gone elsewhere since.
let waiting: string | undefined;
for (const type of ["pointerdown", "keydown"]) globalThis.document?.addEventListener(type, () => (waiting = undefined), true);

/** Replaces what root shows. `focus` names the control to move focus to. */
export function paint(root: HTMLElement, content: Child[], focus?: string): void {
  const active = document.activeElement;
  const key = focus ?? (active instanceof HTMLElement && root.contains(active) ? active.dataset.key : undefined) ?? waiting;
  const caret = active instanceof HTMLInputElement && active.dataset.key === key ? active.selectionStart : null;
  const scrolled = [...root.querySelectorAll<HTMLElement>("[data-key]")].filter((node) => node.scrollTop > 0).map((node) => [node.dataset.key!, node.scrollTop] as const);

  root.replaceChildren(...content.filter((child) => child !== null && child !== undefined && child !== false));

  for (const [name, top] of scrolled) byKey(root, name)?.scrollTo({ top });
  waiting = undefined;
  if (!key) return;
  const target = byKey(root, key);
  if (target?.matches(":disabled")) waiting = key;
  else target?.focus({ preventScroll: true });
  if (caret !== null && target instanceof HTMLInputElement) target.setSelectionRange(caret, caret);
}

/** Has a screen reader read a short message. The region outlives repaints. */
export function announce(text: string): void {
  let region = document.getElementById("announce");
  if (!region) {
    region = el("div", { id: "announce", class: "hidden-text", role: "status" });
    document.body.append(region);
  }
  region.textContent = text;
}
