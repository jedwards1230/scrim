import { Fragment, type Node } from "@milkdown/kit/prose/model";
import type { MarkdownSource, SourceBlock } from "@milkdown/kit/transformer";
import { changes, type Change } from "../versions/diff.ts";
import { merge } from "./merge.ts";
import { restore } from "./restore.ts";

export interface Tools {
  parse(text: string): MarkdownSource | null;
  /** Writes a document out, keeping the text of what is the same in the source, if there is one. */
  serialize(doc: Node, source: MarkdownSource | null): string;
}

/** Blocks next to each other that changed. */
interface Run extends Change {
  grown: number;
}
interface Made {
  run: Run;
  now: readonly Node[];
  /** The blocks of the file that were taken away elsewhere and stand here now. */
  moved: number[];
  text: string | null;
}

const MAX_GROWN = 3;
// Keeps two pieces of text apart that could be read as one.
const RULE = "\n\n***\n\n";

/**
 * Writes a document out by writing only the blocks that changed since it was
 * opened, so that a change takes as long in a large file as in a small one.
 *
 * A block of markdown reads the same wherever it stands, given the blocks next
 * to it and the lines that say where a [link][id] or a footnote goes. So a
 * changed block is written and read back together with those only, and has to
 * leave its neighbours as they were.
 */
export class Writer {
  #tools: Tools;
  #doc: Node;
  #source: MarkdownSource;
  #names: { from: number; to: number }[] | null;
  #made: Made[] = [];

  /** `doc` is on screen for the text of `source`. */
  constructor(tools: Tools, doc: Node, source: MarkdownSource) {
    this.#tools = tools;
    this.#doc = doc;
    this.#source = source;
    const { blocks } = source;
    const fits =
      !!blocks?.length &&
      blocks.every((block) => block) &&
      blocks.length === source.doc.childCount &&
      doc.childCount >= blocks.length &&
      doc.children.every((node, i) => (i < blocks.length ? node.type === source.doc.child(i).type : !node.content.size));
    this.#names = fits ? naming(source) : null;
  }

  /** Null when the document has to be written as a whole. */
  write(doc: Node): string | null {
    if (!this.#names) return null;
    const { source } = this.#source;
    const made: Made[] = [];
    let runs = this.#apart(changes(this.#doc.children, doc.children).map((change) => ({ ...change, grown: 0 })), doc);
    for (let i = 0; i < runs.length; ) {
      const run = runs[i]!;
      const now = doc.children.slice(run.newFrom, run.newTo);
      const moved = this.#moved(runs, run, now);
      const known = this.#made.find((other) => other.run.oldFrom === run.oldFrom && other.run.oldTo === run.oldTo && same(other.now, now) && same(other.moved, moved));
      made[i] = known ?? { run, now, moved, text: this.#part(run, now, moved) ?? (moved.length ? this.#part(run, now, []) : null) };
      if (made[i]!.text !== null) i++;
      else if (run.grown === MAX_GROWN) return null;
      else {
        // Perhaps it can be told from the blocks a bit further away.
        const { oldFrom, oldTo, newFrom, newTo, grown } = run;
        const [up, down] = [oldFrom ? 1 : 0, oldTo < this.#doc.childCount ? 1 : 0];
        runs[i] = { oldFrom: oldFrom - up, oldTo: oldTo + down, newFrom: newFrom - up, newTo: newTo + down, grown: grown + 1 };
        runs = this.#apart(runs, doc);
        i = 0;
      }
    }
    this.#made = made.slice(0, runs.length);

    let [text, at] = ["", 0];
    for (const { run, text: part } of this.#made) {
      const [start, end] = this.#around(run);
      text += source.slice(at, start) + part;
      at = end;
    }
    return text + source.slice(at);
  }

  /** The same runs with a block that has a text and didn't change between any two. */
  #apart(runs: Run[], doc: Node): Run[] {
    const count = this.#source.blocks!.length;
    const out: Run[] = [];
    for (let run of runs) {
      // Blocks at the end that have no text go with the last one that has.
      if (run.oldTo >= count) {
        const up = Math.max(run.oldFrom - count, 0);
        run = { ...run, oldFrom: run.oldFrom - up, newFrom: run.newFrom - up, oldTo: this.#doc.childCount, newTo: doc.childCount };
      }
      const last = out.at(-1);
      if (last && last.oldTo >= run.oldFrom) out[out.length - 1] = { ...last, oldTo: run.oldTo, newTo: run.newTo, grown: Math.max(last.grown, run.grown) };
      else out.push(run);
    }
    return out;
  }

  /** The stretch of the text between a run's neighbours. */
  #around({ oldFrom, oldTo }: Run): [number, number] {
    const { source, blocks } = this.#source;
    return [blocks![oldFrom - 1]?.to ?? 0, blocks![oldTo]?.from ?? source.length];
  }

  /** The blocks that another run took away and that stand in this one now. */
  #moved(runs: Run[], here: Run, now: readonly Node[]): number[] {
    const gone = runs.flatMap((run) => (run === here ? [] : range(run.oldFrom, Math.min(run.oldTo, this.#source.blocks!.length))));
    return gone.filter((i) => now.some((node) => node.eq(this.#doc.child(i))));
  }

  /** What stands there now. Null when that can't be told from its neighbours alone. */
  #part(run: Run, now: readonly Node[], moved: number[]): string | null {
    const { source, blocks, doc } = this.#source;
    const { parse, serialize } = this.#tools;
    const [left, right] = [blocks![run.oldFrom - 1], blocks![run.oldTo]];
    const [start, end] = this.#around(run);
    const low = left?.from ?? 0;
    const names = this.#names!.filter((name) => name.to <= low || name.from >= (right?.to ?? source.length))
      .map((name) => source.slice(name.from, name.to) + RULE)
      .join("");
    const head = names + source.slice(low, left ? left.to : 0);
    const tail = right ? source.slice(right.from, right.to) : "";
    // A block that was moved here keeps its text when it is found here.
    const cut = blocks![Math.min(run.oldTo, blocks!.length) - 1]?.to ?? 0;
    const gap = source.slice(cut, right?.from);
    const found = moved.map((i) => source.slice(blocks![i]!.from, blocks![i]!.to) + "\n\n").join("");
    const old = names + source.slice(low, cut) + (found ? (cut ? "\n\n" : "") + found + gap.replace(/^\n+/, "") : gap) + tail;

    // Read on its own, it has to be what it is in the whole file.
    const before = parse(old);
    const first = before?.blocks?.findIndex((block) => block && block.from >= names.length) ?? -1;
    if (!before || first < 0) return null;
    const count = Math.min(run.oldTo, blocks!.length);
    const is = [...(left ? [run.oldFrom - 1] : []), ...range(run.oldFrom, count), ...moved, ...(right ? [run.oldTo] : [])];
    if (before.doc.childCount - first !== is.length || !is.every((i, at) => before.doc.child(first + at).eq(doc.child(i)))) return null;

    const parts = before.doc.children;
    const [above, below] = [parts.slice(0, first + (left ? 1 : 0)), right ? parts.slice(-1) : []];
    // Copies, because Milkdown knows which file a block that it has read is from.
    const copy = (node: Node) => node.type.create(node.attrs, node.content, node.marks);
    const whole = (some: readonly Node[]) => before.doc.copy(Fragment.from([...above, ...some.map(copy), ...below]));
    const untouched = serialize(whole([...range(run.oldFrom, run.oldTo), ...moved].map((i) => this.#doc.child(i))), before);
    const written = serialize(whole(now), before);
    if (written === untouched && !moved.length) return source.slice(start, end);
    let text = restore(old, merge(untouched, written, old).text, (a, b) => {
      const [one, other] = [parse(a), parse(b)];
      return !!one && !!other && one.doc.eq(other.doc);
    });

    // The end of the file is no block, and stays.
    if (!right) text = text.replace(/\n*$/, /\n*$/.exec(source)![0]);
    if (text.length < head.length + tail.length || !text.startsWith(head) || !text.endsWith(tail)) return null;
    const after = parse(text);
    if (!after?.blocks?.length || !after.blocks.every((block) => block)) return null;
    const [top, last] = [after.blocks[first], after.blocks.at(-1)!];
    if (left && (top?.from !== names.length || top.to !== head.length || !after.doc.child(first).eq(parts[first]!))) return null;
    if (right && (last.from !== text.length - tail.length || !after.doc.lastChild!.eq(below[0]!))) return null;
    // Blocks elsewhere can depend on where a link goes.
    if (named(before) !== named(after)) return null;
    // And what changed has to read as it is on screen.
    const plain = parse(serialize(whole(now), null));
    if (!plain || serialize(plain.doc, null) !== serialize(after.doc, null)) return null;
    return text.slice(head.length, text.length - tail.length);
  }
}

/** The places in a text that say where a [link][id] or a footnote goes. */
function naming({ source, blocks, detached, doc }: MarkdownSource): { from: number; to: number }[] {
  const within = blocks!.filter(
    (block, i): block is SourceBlock => !!block && !doc.child(i).isTextblock && /^[ \t>*+\-\d.)]*\[[^\]\n]+\]:/m.test(source.slice(block.from, block.to)),
  );
  return [...detached, ...within].sort((a, b) => a.from - b.from);
}

const named = (of: MarkdownSource) => naming(of).map((name) => of.source.slice(name.from, name.to)).join("\0");
const range = (from: number, to: number) => Array.from({ length: Math.max(to - from, 0) }, (_, i) => from + i);
const same = <T>(a: readonly T[], b: readonly T[]) => a.length === b.length && a.every((one, i) => one === b[i]);
