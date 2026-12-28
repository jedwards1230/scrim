import { changes, type Change } from "../versions/diff.ts";

/** Lines both sides changed, each in its own way. */
export interface Clash {
  mine: string;
  theirs: string;
}

type Side = 0 | 1; // mine, theirs
interface Hunk extends Change {
  side: Side;
}
/** Changes that touch the same lines, and so are settled together. */
interface Group {
  from: number;
  to: number;
  hunks: Hunk[];
}

/**
 * Puts two people's changes to one text together, line by line. Changes to
 * different lines are both kept, also when both added some in one place. Where
 * both changed the same lines, or wrote lines side by side that look like two
 * versions of one text, the preferred side is used and the pair comes back as a
 * clash.
 */
export function merge(base: string, mine: string, theirs: string, prefer: "mine" | "theirs" = "mine"): { text: string; clashes: Clash[] } {
  if (mine === theirs || theirs === base) return { text: mine, clashes: [] };
  if (mine === base) return { text: theirs, clashes: [] };

  // The line breaks at the end are no line of the text. Taken for one, a file
  // that lost its last break would pull two paragraphs together.
  const [[baseText, baseEnd], [myText, myEnd], [theirText, theirEnd]] = [cut(base), cut(mine), cut(theirs)] as const;
  const end = myEnd === baseEnd ? theirEnd : myEnd;

  const lines = baseText.split("\n");
  const sides = [myText.split("\n"), theirText.split("\n")] as const;
  const written = (hunk: Hunk) => sides[hunk.side].slice(hunk.newFrom, hunk.newTo);
  const hunks = ([0, 1] as const)
    .flatMap((side) => settled(lines, sides[side]).map((change): Hunk => ({ ...change, side })))
    .sort((a, b) => a.oldFrom - b.oldFrom || a.oldTo - b.oldTo || a.side - b.side);

  const groups: Group[] = [];
  for (const hunk of hunks) {
    const last = groups.at(-1);
    const twice = last?.hunks.some((other) => other.side !== hunk.side && other.oldTo === hunk.oldFrom && alike(written(other), written(hunk)));
    if (last && (hunk.oldFrom < last.to || twice)) {
      last.to = Math.max(last.to, hunk.oldTo);
      last.hunks.push(hunk);
    } else groups.push({ from: hunk.oldFrom, to: hunk.oldTo, hunks: [hunk] });
  }

  /** What one side made of a group's lines. */
  const made = (group: Group, side: Side) => {
    const out: string[] = [];
    let at = group.from;
    for (const hunk of group.hunks) {
      if (hunk.side !== side) continue;
      out.push(...lines.slice(at, hunk.oldFrom), ...written(hunk));
      at = hunk.oldTo;
    }
    return [...out, ...lines.slice(at, group.to)];
  };

  const out: string[] = [];
  const clashes: Clash[] = [];
  let at = 0;
  for (const group of groups) {
    out.push(...lines.slice(at, group.from));
    at = group.to;
    if (new Set(group.hunks.map((hunk) => hunk.side)).size === 1) {
      out.push(...made(group, group.hunks[0]!.side));
      continue;
    }
    const [ours, others] = [made(group, 0), made(group, 1)];
    if (ours.join("\n") !== others.join("\n")) clashes.push({ mine: ours.join("\n").trim(), theirs: others.join("\n").trim() });
    out.push(...(prefer === "mine" ? ours : others));
  }
  out.push(...lines.slice(at));
  return { text: out.join("\n") + end, clashes };
}

/**
 * Whether `now` still has every line that `added` put into `base`, where it put
 * them: then it was written by somebody who had `added` in front of them.
 */
export function builtOn(base: string, added: string, now: string): boolean {
  const [old, mine] = [base.split("\n"), added.split("\n")];
  const news = changes(old, mine).filter((change) => mine.slice(change.newFrom, change.newTo).some((line) => line.trim()));
  const since = changes(mine, now.split("\n"));
  return news.length > 0 && news.every(({ newFrom, newTo }) => !since.some((change) => change.oldFrom < newTo && change.oldTo > newFrom));
}

function cut(text: string): [string, string] {
  const end = /\n*$/.exec(text)![0];
  return [text.slice(0, text.length - end.length), end];
}

/**
 * The changes, each as far up as it can stand. A new paragraph can be read as
 * "a blank line and the text" or as "the text and a blank line": both sides have
 * to be read the same way to be compared.
 */
function settled(a: string[], b: string[]): Change[] {
  let before = 0;
  return changes(a, b).map((change) => {
    const { oldFrom, oldTo, newFrom, newTo } = change;
    let up = 0;
    const [text, last] = oldFrom === oldTo ? [b, newTo - 1] : [a, oldTo - 1];
    if (oldFrom === oldTo || newFrom === newTo) while (oldFrom - up > before && a[oldFrom - up - 1] === text[last - up]) up++;
    before = oldTo - up;
    return { oldFrom: oldFrom - up, oldTo: oldTo - up, newFrom: newFrom - up, newTo: newTo - up };
  });
}

/** The same lines, or a line of one begins a line of the other. */
function alike(a: string[], b: string[]): boolean {
  if (a.length && a.join("\n") === b.join("\n")) return true;
  const said = b.filter((line) => line.trim());
  return a.some((line) => line.trim() && said.some((other) => line.startsWith(other) || other.startsWith(line)));
}
