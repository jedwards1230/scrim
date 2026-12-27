/**
 * Finds the words at the spot a comment is attached to. The hub stores only a
 * structural selector, so this looks the element up in the page's own file.
 */
import { textOf, type Host } from "../shared/host.ts";
import type { Anchor } from "./data.ts";

const MAX_QUOTE = 140;
const SELECTOR = /^body( > [a-z][a-z0-9-]*:nth-of-type\([0-9]+\))+$/;

function pageFile(page: string): string {
  if (page === "" || page.endsWith("/")) return `${page}index.html`;
  return /\.html?$/i.test(page) ? page : `${page}/index.html`;
}

/**
 * A selector picked from the live page names the same element in the file only
 * if no script could have moved things, so a page with scripts gives nothing:
 * no quote is better than the wrong one.
 */
function canChangeItself(page: Document): boolean {
  const scripts = [...page.querySelectorAll("script")].some((script) => !script.type || script.type === "module" || /(java|ecma)script/i.test(script.type));
  return scripts || [...page.querySelectorAll("*")].some((node) => node.getAttributeNames().some((name) => name.startsWith("on")));
}

export function quoteFrom(html: string, selector: string): string {
  if (!SELECTOR.test(selector)) return "";
  // The hub wraps a bare fragment in a page of its own (its skeleton).
  const whole = /<(!doctype|html)([\s/>]|$)/i.test(html) ? html : `<!doctype html><body>${html}`;
  // A parsed document is inert: it runs no script and loads nothing.
  const page = new DOMParser().parseFromString(whole, "text/html");
  if (canChangeItself(page)) return "";
  const spot = page.querySelector(selector);
  if (!spot) return "";
  spot.querySelectorAll("style, template, noscript").forEach((node) => node.remove());
  const words = (spot.textContent?.trim() || spot.getAttribute("alt") || spot.getAttribute("aria-label") || "").replace(/\s+/g, " ").trim();
  const letters = [...words];
  return letters.length > MAX_QUOTE ? `${letters.slice(0, MAX_QUOTE - 1).join("").trimEnd()}…` : words;
}

/** Reads each page at most once per version. Resolves to "" whenever the words aren't certain. */
export class Quotes {
  private readonly files = new Map<string, Promise<string | null>>();

  constructor(
    private readonly host: Host,
    private readonly canvas: string,
  ) {}

  /** version is the one the thread was started on; the file has to be that one. */
  async find(anchor: Anchor, version: string): Promise<string> {
    const key = `${version}\n${anchor.page}`;
    let file = this.files.get(key);
    if (!file) this.files.set(key, (file = this.load(anchor.page, version)));
    const html = await file;
    return html === null ? "" : quoteFrom(html, anchor.selector);
  }

  private async load(page: string, version: string): Promise<string | null> {
    const outcome = await this.host.read("read_file", { id: this.canvas, path: pageFile(page) });
    if (outcome.state !== "done") return null;
    // The version comes as a text block after the file, also where a host drops _meta.
    const last = outcome.result.content?.at(-1);
    return last?.type === "text" && last.text === `version: ${version}` ? textOf(outcome.result) : null;
  }
}
