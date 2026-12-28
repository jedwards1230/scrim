import { changes } from "../versions/diff.ts";

/** A file's text with plain line breaks, and how to turn an edited version back into the file's own bytes. */
export interface Decoded {
  text: string;
  encode(edited: string): Uint8Array<ArrayBuffer>;
}

const BOM = "\uFEFF";

/** Null when the bytes are not text, which editing would damage. */
export function decode(bytes: ArrayBuffer): Decoded | null {
  let raw: string;
  try {
    raw = new TextDecoder("utf-8", { fatal: true, ignoreBOM: true }).decode(bytes);
  } catch {
    return null;
  }
  const mark = raw.startsWith(BOM) ? BOM : "";
  const lines = raw.slice(mark.length).split("\n");
  const windows = lines.map((line, i) => i < lines.length - 1 && line.endsWith("\r"));
  const plain = lines.map((line, i) => (windows[i] ? line.slice(0, -1) : line));
  const some = windows.filter(Boolean).length;
  // Lines somebody adds end like most of the others do.
  const most = some * 2 > lines.length - 1;

  return {
    text: plain.join("\n"),
    encode(edited) {
      let text = edited;
      if (some) {
        const now = edited.split("\n");
        const ends = now.map(() => most);
        // The last line had no break of its own to keep.
        windows[windows.length - 1] = most;
        let [from, to] = [0, 0];
        const keep = (until: number) => {
          while (from < until) ends[to++] = windows[from++]!;
        };
        for (const change of changes(plain, now)) {
          keep(change.oldFrom);
          [from, to] = [change.oldTo, change.newTo];
        }
        keep(plain.length);
        text = now.map((line, i) => (i < now.length - 1 ? line + (ends[i] ? "\r\n" : "\n") : line)).join("");
      }
      return new TextEncoder().encode(mark + text);
    },
  };
}

/**
 * Front matter: the settings between --- lines at the top of a file. The editor
 * would take those lines for a rule and a heading, so they are kept apart. A
 * rule that opens a document isn't one: settings start with a name and a colon,
 * unless they are `known` to be settings, which somebody may be writing just now.
 */
export function splitFront(text: string, known = false): { open: string; settings: string; close: string; body: string } {
  const found =
    /^(---[ \t]*\n)(\s*(?:#|["']?[\w-][^\n:]*:(?:\s|$))[^]*?)(\n---[ \t]*(?:\n+|$))/.exec(text) ??
    (known ? /^(---[ \t]*\n)([^]*?)(\n---[ \t]*(?:\n+|$))/.exec(text) : null);
  const [all = "", open = "", settings = "", close = ""] = found ?? [];
  return { open, settings, close, body: text.slice(all.length) };
}
