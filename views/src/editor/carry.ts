import { computeDocDiff, createNodeSignature, joinTouching, type ChangeRange } from "@milkdown/kit/prose";
import { Fragment, type Node } from "@milkdown/kit/prose/model";
import type { EditorState, Transaction } from "@milkdown/kit/prose/state";
import { StepMap, Transform } from "@milkdown/kit/prose/transform";
import { changes, type Change } from "../versions/diff.ts";

const MAX_PAIRS = 10000;

/** What the editor works out by itself, and markdown doesn't say. */
const OWN = { heading: ["id"], list_item: ["label"] };
const signature = createNodeSignature(OWN);

/**
 * Makes a change from elsewhere on screen, around what is being typed there.
 * `now` is the document as its markdown says it, and `next` what that becomes.
 * The screen can hold more than `now`: a space at the end of a line, or a new
 * empty paragraph. That stays, and so does the cursor.
 */
export function carry(state: EditorState, now: Node, next: Node): Transaction {
  const screen = state.doc;
  try {
    const typed = ranges(now, screen);
    const cursor = moves(typed).invert().map(state.selection.head);
    const changed = ranges(now, next, 0, 0, cursor);
    const tr = put(state.tr, changed, next, typed, -1);
    // The other way round has to give the same document, or it isn't right.
    if (signature(tr.doc) === signature(put(new Transform(next), typed, screen, changed, 1).doc)) return tr;
  } catch {
    // They are in each other's way.
  }
  try {
    const tr = put(state.tr, ranges(screen, next), next, [], -1);
    if (signature(tr.doc) === signature(next)) return tr;
  } catch {
    // Not possible in pieces.
  }
  return state.tr.replaceWith(0, screen.content.size, next.content);
}

/**
 * Applies changes that end up as in `source` to a document that has had `other`
 * changes since. Of two insertions in one place, the one with side -1 is first.
 */
function put<T extends Transform>(tr: T, some: ChangeRange[], source: Node, other: ChangeRange[], side: -1 | 1): T {
  const map = moves(other);
  for (const { fromA, toA, fromB, toB } of [...some].reverse()) {
    const from = map.mapResult(fromA, fromA === toA ? side : 1);
    const to = fromA === toA ? from : map.mapResult(toA, -1);
    if (from.deletedAcross && to.deletedAcross) continue;
    tr.replace(from.pos, to.pos, source.slice(fromB, toB));
  }
  tr.doc.check();
  return tr;
}

const moves = (some: ChangeRange[]) => new StepMap(some.flatMap(({ fromA, toA, fromB, toB }) => [fromA, toA - fromA, toB - fromB]));

/**
 * What differs between two nodes. A paragraph is compared with the one it most
 * likely became, so that one added above it isn't taken for a change to it.
 * When some have changed places, it is the one at `cursor` that didn't move.
 */
function ranges(a: Node, b: Node, startA = 0, startB = 0, cursor = -1): ChangeRange[] {
  const [atA, atB] = [starts(a, startA), starts(b, startB)];
  const found: ChangeRange[] = [];
  const here = atA.findLastIndex((at) => at < cursor);
  for (const { oldFrom, oldTo, newFrom, newTo } of aligned(a.children, b.children, here)) {
    let [i, j] = [oldFrom, newFrom];
    const upTo = (p: number, q: number) => {
      if (p > i || q > j) found.push({ fromA: atA[i]!, toA: atA[p]!, fromB: atB[j]!, toB: atB[q]! });
      [i, j] = [p + 1, q + 1];
    };
    for (const [p, q] of pairs(a.children.slice(oldFrom, oldTo), b.children.slice(newFrom, newTo))) {
      upTo(oldFrom + p, newFrom + q);
      found.push(...inside(a, b, oldFrom + p, newFrom + q, atA[oldFrom + p]!, atB[newFrom + q]!, cursor));
    }
    upTo(oldTo, newTo);
  }
  return joinTouching(found);
}

function aligned(old: readonly Node[], now: readonly Node[], here: number): Change[] {
  const [a, b] = [old.map(signature), now.map(signature)];
  const found = changes(a, b);
  if (!found.some(({ oldFrom, oldTo }) => oldFrom <= here && here < oldTo)) return found;
  // It went to a place that is new, never to an old copy of the same line.
  const places = found.flatMap(({ newFrom, newTo }) => now.slice(newFrom, newTo).map((_, i) => newFrom + i));
  let to = places.find((j) => b[j] === a[here]);
  if (to === undefined) {
    const scores = places.map((j) => alike(old[here]!, now[j]!));
    const best = Math.max(0, ...scores);
    if (best < Math.max(words(old[here]!).size, 1) / 4) return found; // less than half of it
    to = places[scores.indexOf(best)]!;
  }
  const part = (from: number, end: number, start: number, stop: number) =>
    changes(a.slice(from, end), b.slice(start, stop)).map(({ oldFrom, oldTo, newFrom, newTo }) => ({
      oldFrom: oldFrom + from,
      oldTo: oldTo + from,
      newFrom: newFrom + start,
      newTo: newTo + start,
    }));
  return [part(0, here, 0, to), part(here, here + 1, to, to + 1), part(here + 1, a.length, to + 1, b.length)].flat();
}

/** Where each child of a node starts, and where the last one ends. */
function starts(parent: Node, at: number): number[] {
  return [at, ...parent.children.map((child) => (at += child.nodeSize))];
}

function inside(a: Node, b: Node, i: number, j: number, atA: number, atB: number, cursor: number): ChangeRange[] {
  const [x, y] = [a.child(i), b.child(j)];
  if (!x.isTextblock && !x.isAtom && signature(x.copy()) === signature(y.copy())) return ranges(x, y, atA + 1, atB + 1, cursor);
  const found = computeDocDiff(a.copy(Fragment.from(x)), b.copy(Fragment.from(y)), { ignoreAttrs: OWN });
  return found.map((change) => ({ fromA: change.fromA + atA, toA: change.toA + atA, fromB: change.fromB + atB, toB: change.toB + atB }));
}

/** Which of the old nodes became which of the new ones: the most alike, in order. */
function pairs(old: readonly Node[], now: readonly Node[]): [number, number][] {
  if (old.length * now.length > MAX_PAIRS) return [];
  const best = Array.from({ length: old.length + 1 }, () => new Array<number>(now.length + 1).fill(0));
  const score = old.map((_, i) => now.map((_, j) => alike(old[i]!, now[j]!)));
  for (let i = old.length - 1; i >= 0; i--) {
    for (let j = now.length - 1; j >= 0; j--) best[i]![j] = Math.max(best[i + 1]![j]!, best[i]![j + 1]!, score[i]![j]! && score[i]![j]! + best[i + 1]![j + 1]!);
  }
  const found: [number, number][] = [];
  for (let [i, j] = [0, 0]; i < old.length && j < now.length; ) {
    if (best[i]![j] === best[i + 1]![j]) i++;
    else if (best[i]![j] === best[i]![j + 1]) j++;
    else found.push([i++, j++]);
  }
  return found;
}

/** How much of their text two nodes share: 0 when one can't have become the other. */
function alike(a: Node, b: Node): number {
  if (a.type !== b.type) return 0;
  const [x, y] = [words(a), words(b)];
  const both = [...x].filter((word) => y.has(word)).length;
  return 0.01 + both ** 2 / Math.max(x.size, y.size, 1);
}

const known = new WeakMap<Node, Set<string>>();
function words(node: Node): Set<string> {
  let found = known.get(node);
  if (!found) known.set(node, (found = new Set(node.textBetween(0, node.content.size, " ").split(/\s+/).filter(Boolean))));
  return found;
}
