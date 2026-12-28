/** What differs between two texts, line by line. No DOM, so diff.test.ts covers it. */

/** Lines [oldFrom, oldTo) of the old text became lines [newFrom, newTo) of the new one. */
export interface Change {
  oldFrom: number;
  oldTo: number;
  newFrom: number;
  newTo: number;
}

// Texts further apart than this many lines are shown as one change. Finding the
// smallest difference takes time and memory with the square of it.
const MAX_EDITS = 1000;

export function changes<T>(a: readonly T[], b: readonly T[]): Change[] {
  let start = 0;
  while (start < a.length && start < b.length && a[start] === b[start]) start++;
  let endA = a.length;
  let endB = b.length;
  while (endA > start && endB > start && a[endA - 1] === b[endB - 1]) {
    endA--;
    endB--;
  }
  if (start === endA && start === endB) return [];
  const kept = common(a.slice(start, endA), b.slice(start, endB));
  if (!kept) return [{ oldFrom: start, oldTo: endA, newFrom: start, newTo: endB }];

  const found: Change[] = [];
  let [x, y] = [start, start];
  for (const [i, j] of [...kept.map(([i, j]) => [i + start, j + start] as const), [endA, endB] as const]) {
    if (i > x || j > y) found.push({ oldFrom: x, oldTo: i, newFrom: y, newTo: j });
    [x, y] = [i + 1, j + 1];
  }
  return found;
}

/** The pairs of lines both texts keep (Myers' greedy algorithm), or null when they are too far apart. */
function common<T>(a: readonly T[], b: readonly T[]): [number, number][] | null {
  const furthest = new Map<number, number>([[1, 0]]);
  const steps: Map<number, number>[] = [];
  for (let edits = 0; edits <= Math.min(a.length + b.length, MAX_EDITS); edits++) {
    const reached = new Map<number, number>();
    for (let k = -edits; k <= edits; k += 2) {
      let x = down(furthest, k, edits) ? furthest.get(k + 1)! : furthest.get(k - 1)! + 1;
      while (x < a.length && x - k < b.length && a[x] === b[x - k]) x++;
      reached.set(k, x);
      if (x >= a.length && x - k >= b.length) return walkBack(steps, a.length, b.length);
    }
    steps.push(reached);
    for (const [k, x] of reached) furthest.set(k, x);
  }
  return null;
}

const down = (furthest: Map<number, number>, k: number, edits: number) => k === -edits || (k !== edits && furthest.get(k - 1)! < furthest.get(k + 1)!);

function walkBack(steps: Map<number, number>[], x: number, y: number): [number, number][] {
  const kept: [number, number][] = [];
  for (let edits = steps.length; edits > 0; edits--) {
    const before = steps[edits - 1]!;
    const k = x - y;
    const from = down(before, k, edits) ? k + 1 : k - 1;
    const fromX = before.get(from)!;
    const startX = from === k + 1 ? fromX : fromX + 1; // where the shared run after this edit began
    while (x > startX) kept.push([--x, --y]);
    [x, y] = [fromX, fromX - from];
  }
  while (x > 0) kept.push([--x, --y]);
  return kept.reverse();
}

export type Row =
  | { kind: "same" | "changed"; text: string }
  | { kind: "gap" }
  /** Lines only the other text has, at this place. */
  | { kind: "missing"; count: number };

const CONTEXT = 2;
const MAX_ROWS = 200;
const MAX_LINE = 240;

/** One side of the comparison: its changed lines, with a little around each. */
export function rows(side: "old" | "new", a: string[], b: string[], found: Change[]): Row[] {
  const [mine, other] = side === "old" ? [a, b] : [b, a];
  const out: Row[] = [];
  let shown = 0; // lines of `mine` already dealt with
  found.forEach((change, n) => {
    const [from, to, otherFrom, otherTo] = side === "old" ? [change.oldFrom, change.oldTo, change.newFrom, change.newTo] : [change.newFrom, change.newTo, change.oldFrom, change.oldTo];
    const next = found[n + 1];
    const until = Math.min(mine.length, to + CONTEXT, next ? (side === "old" ? next.oldFrom : next.newFrom) : mine.length);
    const first = Math.max(shown, from - CONTEXT);
    if (first > shown) out.push({ kind: "gap" });
    for (let i = first; i < from; i++) out.push({ kind: "same", text: clip(mine[i]!) });
    for (let i = from; i < to; i++) out.push({ kind: "changed", text: clip(mine[i]!, other[otherFrom + i - from]) });
    if (from === to) out.push({ kind: "missing", count: otherTo - otherFrom });
    for (let i = to; i < until; i++) out.push({ kind: "same", text: clip(mine[i]!) });
    shown = until;
  });
  if (shown < mine.length || out.length > MAX_ROWS) out.splice(MAX_ROWS, Infinity, { kind: "gap" });
  return out;
}

/** How many rows to show at first, so that the page needs no scroll box: about ten lines of 40 characters. */
export function fitting(lines: Row[]): number {
  let room = 10;
  const end = lines.findIndex((row) => (room -= "text" in row ? Math.ceil((row.text.length + 1) / 40) : 1) < 0);
  return end < 0 ? lines.length : Math.max(1, end);
}

/** Cuts a very long line down to where it starts to differ from the other one. */
function clip(line: string, other = ""): string {
  if (line.length <= MAX_LINE) return line;
  let same = 0;
  while (same < line.length && line[same] === other[same]) same++;
  const from = same === line.length ? 0 : Math.max(0, same - 40);
  return `${from ? "…" : ""}${line.slice(from, from + MAX_LINE)}${from + MAX_LINE < line.length ? "…" : ""}`;
}
