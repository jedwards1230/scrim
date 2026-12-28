import { changes, type Change } from "../versions/diff.ts";

const MAX_PIECES = 20000;
const MAX_CHECKS = 60;

/**
 * The editor writes a whole paragraph its own way when one word of it changes:
 * [[Page]] becomes \[\[Page]], &nbsp; a plain character, $\{a\}$ loses its
 * backslashes. This goes back to how the file spelled everything that means the
 * same either way, so that only what the person changed is changed.
 *
 * `same` says whether two texts are the same document.
 */
export function restore(source: string, written: string, same: (a: string, b: string) => boolean): string {
  if (source === written) return written;
  const [old, now] = [source.split("\n"), written.split("\n")];
  const code = inCode(now);
  // A link can depend on a line elsewhere that says where it goes.
  const targets = now.filter((line) => /^ {0,3}\[[^\]]+\]:/.test(line)).join("\n");
  const out: string[] = [];
  let at = 0;
  for (const { oldFrom, oldTo, newFrom, newTo } of changes(old, now)) {
    out.push(...now.slice(at, newFrom));
    at = newTo;
    const lines = now.slice(newFrom, newTo);
    if (!lines.length || code[newFrom]) {
      out.push(...lines);
      continue;
    }
    // Compared together with the lines around it, up to a blank one.
    let [from, to] = [newFrom, newTo];
    while (from > 0 && now[from - 1]!.trim()) from--;
    while (to < now.length && now[to]!.trim()) to++;
    const part = (text: string) => `${dedent([...now.slice(from, newFrom), ...text.split("\n"), ...now.slice(newTo, to)])}\n\n${targets}`;
    const text = lines.join("\n");
    const known = part(text);
    out.push(respell(old.slice(oldFrom, oldTo).join("\n"), text, (other) => same(part(other), known)));
  }
  out.push(...now.slice(at));
  const text = out.join("\n");
  return text === written || same(text, written) ? text : written;
}

function respell(old: string, now: string, ok: (text: string) => boolean): string {
  // What other tools give a meaning, and markdown doesn't: [[a link]], > [!NOTE].
  const plain = now
    .replace(/(\\?!)?\\\[\\\[(?=[^[\]\n]+\]\])/g, (_, mark) => `${mark ? "!" : ""}[[`)
    .replace(/\\\[(?=![A-Za-z]+\])/g, "[")
    .replace(/(?<=\S[ \t])\\\*(?=[ \t])/g, "*");
  const text = plain !== now && ok(plain) ? plain : now;

  const [a, b] = [pieces(old), pieces(text)];
  if (!old || a.length + b.length > MAX_PIECES) return text;
  const found = changes(a, b);
  const back = new Set<Change>();
  const spelled = (more: Change[]) => {
    let [made, at] = ["", 0];
    for (const change of found) {
      made += b.slice(at, change.newFrom).join("");
      made += back.has(change) || more.includes(change) ? a.slice(change.oldFrom, change.oldTo).join("") : b.slice(change.newFrom, change.newTo).join("");
      at = change.newTo;
    }
    return made + b.slice(at).join("");
  };
  let checks = 0;
  const take = (some: Change[]) => {
    if (checks++ >= MAX_CHECKS || !ok(spelled(some))) return false;
    for (const change of some) back.add(change);
    return true;
  };
  // Mostly one place was edited, and everything around it can go back at once.
  const search = (some: Change[]) => {
    if (!some.length || take(some) || some.length === 1) return;
    search(some.slice(0, some.length >> 1));
    search(some.slice(some.length >> 1));
  };
  search(found);
  // Some only go in pairs, such as the < and > around an address.
  const left = found.filter((change) => !back.has(change));
  for (let i = 0; i + 1 < left.length; i++) if (take([left[i]!, left[i + 1]!])) i++;
  return spelled([]);
}

const pieces = (text: string) => text.match(/\n|[^\S\n]+|[\p{L}\p{N}_]+|[^]/gu) ?? [];

function dedent(lines: string[]): string {
  const indent = /^ */.exec(lines[0]!)![0].length;
  return lines.map((line) => (line.slice(0, indent).trim() ? line.trimStart() : line.slice(indent))).join("\n");
}

/** For each line, whether it is inside a fenced block of code. */
function inCode(lines: string[]): boolean[] {
  let fence = "";
  return lines.map((line) => {
    const mark = /^[\s>]*(?:(?:[-*+]|\d+[.)])\s+)*(`{3,}|~{3,})(.*)$/.exec(line);
    if (fence) {
      if (mark && mark[1]!.startsWith(fence) && !mark[2]!.trim()) fence = "";
      return true;
    }
    if (mark) fence = mark[1]!;
    return !!mark;
  });
}
