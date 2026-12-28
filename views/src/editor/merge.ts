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
 * both changed the same lines, or added lines that look like two versions of one
 * text, the preferred side is used and the pair comes back as a clash.
 */
export function merge(base: string, mine: string, theirs: string, prefer: "mine" | "theirs" = "mine"): { text: string; clashes: Clash[] } {
  if (mine === theirs || theirs === base) return { text: mine, clashes: [] };
  if (mine === base) return { text: theirs, clashes: [] };

  const lines = base.split("\n");
  const sides = [mine.split("\n"), theirs.split("\n")] as const;
  const hunks = ([0, 1] as const)
    .flatMap((side) => changes(lines, sides[side]).map((change): Hunk => ({ ...change, side })))
    .sort((a, b) => a.oldFrom - b.oldFrom || a.oldTo - b.oldTo || a.side - b.side);

  const groups: Group[] = [];
  for (const hunk of hunks) {
    const last = groups.at(-1);
    if (last && (hunk.oldFrom < last.to || sameAddition(last, hunk, sides))) {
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
      out.push(...lines.slice(at, hunk.oldFrom), ...sides[side].slice(hunk.newFrom, hunk.newTo));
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
  return { text: out.join("\n"), clashes };
}

/** Both sides added lines in one place, and a line of one begins a line of the other. */
function sameAddition(last: Group, hunk: Hunk, sides: readonly [string[], string[]]): boolean {
  const before = last.hunks[0]!;
  if (last.from !== last.to || hunk.oldFrom !== last.to || hunk.oldTo !== last.to || hunk.side === before.side) return false;
  const [a, b] = [before, hunk].map((h) => sides[h.side].slice(h.newFrom, h.newTo)) as [string[], string[]];
  if (a.join("\n") === b.join("\n")) return true;
  const said = b.filter((line) => line.trim());
  return a.some((line) => line.trim() && said.some((other) => line.startsWith(other) || other.startsWith(line)));
}
