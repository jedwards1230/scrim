import assert from "node:assert/strict";
import { test } from "node:test";
import { documentSerializerCtx, Editor, preserveSourceCtx, schemaCtx, serializerCtx, sourceParserCtx } from "@milkdown/kit/core";
import { commonmark } from "@milkdown/kit/preset/commonmark";
import { gfm } from "@milkdown/kit/preset/gfm";
import { Fragment, type Node } from "@milkdown/kit/prose/model";
import { Writer, type Tools } from "./write.ts";

const { ctx } = await Editor.make()
  .config((ctx) => ctx.set(preserveSourceCtx, true))
  .use(commonmark)
  .use(gfm)
  .enableView(false)
  .create();
const schema = ctx.get(schemaCtx);
let read = 0;
const tools: Tools = {
  parse(text) {
    read += text.length;
    return ctx.get(sourceParserCtx)(text).source;
  },
  serialize: (doc, source) => ctx.get(documentSerializerCtx)(doc, source && { current: source, previous: null }),
};
const parse = (text: string) => tools.parse(text)!;
const blocks = (text: string) => [...parse(text).doc.children];

/** Opens a text, changes its blocks one time after another, and gives the last result. */
function edited(text: string, ...edits: ((blocks: Node[]) => void)[]): string | null {
  const source = parse(text);
  const writer = new Writer(tools, source.doc, source);
  assert.equal(writer.write(source.doc), text);
  const now = [...source.doc.children];
  let out: string | null = null;
  for (const edit of edits) {
    edit(now);
    out = writer.write(source.doc.copy(Fragment.from(now)));
  }
  return out;
}
const add = (i: number, text: string) => (now: Node[]) => void (now[i] = now[i]!.copy(now[i]!.content.addToEnd(schema.text(text))));

test("only the paragraph that changed is written again", () => {
  const text = "Title\n=====\n\n* a\n+ b\n\nSee [[Page]] *now*\n\n| a |\n|---|\n| b |\n\n\n~~~\nx\n~~~\nEnd";
  assert.equal(edited(text, add(3, "!")), text.replace("now*", "now*!"));
  assert.equal(edited(text, add(0, "s"), add(6, ".")), text.replace("Title\n=====", "# Titles").replace(/End$/, "End."));
  assert.equal(edited(text, (now) => void now.splice(3, 1)), text.replace("See [[Page]] *now*\n\n", ""));
  assert.equal(edited(text, add(6, "."), (now) => void now.splice(6, 1, ...blocks(text).slice(6))), text);
});

test("what stands next to a change reads as it did", () => {
  // The two lists would be one without the paragraph.
  assert.equal(edited("- a\n\nx\n\n- b\n\ny\n", (now) => void now.splice(1, 1)), "- a\n\n* b\n\ny\n");
  assert.equal(edited("a\n\nb\n", (now) => void now.splice(1, 0, ...blocks("```\nx\n```"))), "a\n\n```\nx\n```\n\nb\n");
  assert.equal(edited("a\n\nb\n", (now) => void now.push(...blocks("c"))), "a\n\nb\n\nc\n");
  assert.equal(edited("a\n\nb\n", (now) => void now.unshift(...blocks("# c"))), "# c\n\na\n\nb\n");
});

test("a block that is moved keeps its text", () => {
  const table = "| a   | b |\n|---|:-:|\n| 1 | 2 |";
  const text = `One\n\n${table}\n\nTwo\n\nThree\n\nFour\n`;
  assert.equal(edited(text, (now) => void now.splice(3, 0, ...now.splice(1, 1))), `One\n\nTwo\n\nThree\n\n${table}\n\nFour\n`);
  assert.equal(edited(text, (now) => void now.unshift(...now.splice(1, 1))), `${table}\n\nOne\n\nTwo\n\nThree\n\nFour\n`);
  // Cut and pasted, it is another node.
  assert.equal(edited(text, (now) => void now.push(...blocks(table), ...now.splice(1, 1, ...blocks("New")).slice(1))), `One\n\nNew\n\nTwo\n\nThree\n\nFour\n\n${table}\n`);
});

test("links that are defined elsewhere stay links", () => {
  const text = "See [this][a].\n\nMiddle.\n\nAnd [that][a], [^1].\n\nLast.\n\n[a]: https://example.com\n\n[^1]: A note.\n";
  assert.equal(edited(text, add(1, "!")), text.replace("Middle.", "Middle.!"));
  assert.equal(edited(text, add(2, "!")), text.replace("[^1].\n", "[^1].!\n"));
  // Then other blocks can read differently.
  assert.equal(edited("a\n\n[^1] b\n\nc\n\nd\n\ne\n\nf\n\ng\n", (now) => void now.push(...blocks("[^1]: x"))), null);
});

test("a change takes no longer in a large file", () => {
  const text = Array.from({ length: 400 }, (_, i) => `## Part ${i}\n\nSome words for ${i}.\n\n- one\n- two\n`).join("\n");
  const source = parse(text);
  const writer = new Writer(tools, source.doc, source);
  const now = [...source.doc.children];
  read = 0;
  for (const i of [1, 601, 1198]) add(i, "!")(now);
  assert.equal(writer.write(source.doc.copy(Fragment.from(now))), text.replace("for 0.", "for 0.!").replace("for 200.", "for 200.!").replace("for 399.", "for 399.!"));
  assert.ok(read < 3000, `${read} characters were read`);
  // The parts that stayed the same since aren't written again.
  read = 0;
  add(1, "?")(now);
  writer.write(source.doc.copy(Fragment.from(now)));
  assert.ok(read < 1000, `${read} characters were read`);
});

test("whatever changes, the text is that of the document", () => {
  let seed = Number(process.env.SEED ?? 7);
  const any = (n: number) => Math.floor(((seed = (seed * 48271) % 2147483647) / 2147483647) * n);
  const pick = <T>(some: readonly T[]) => some[any(some.length)]!;
  const parts = ["# H", "H\n===", "a b", "a\nb", "- a\n- b", "* a\n\n  b", "1. a\n2. b", "3) c", "> q\n> - r", "```\nx\n```", "~~~\n- y\n~~~", "    code", "| a |\n|---|\n| b |", "***", "---", "<div>\n\nx\n\n</div>", "<!-- c -->", "[l][d] m", "[d]: /x", "n[^f]", "[^f]: note", "[[w]]", "a  \nb", "\\* s", "$a_b$"];
  const words = ["x", "- ", "1. ", "# ", "[d]", "[^f]", "*", "_", "`", "<b>", "|", "---", "&amp;", "\\", ">"];
  // How the document reads, whichever way it is written.
  const meaning = (doc: Node) => {
    const serialize = ctx.get(serializerCtx);
    return serialize(parse(serialize(doc)).doc);
  };
  let [part, whole] = [0, 0];
  for (let round = 0; round < Number(process.env.ROUNDS ?? 100); round++) {
    const text = Array.from({ length: 3 + any(8) }, () => pick(parts)).join(pick(["\n\n", "\n\n", "\n\n\n"])) + pick(["", "\n", "\n\n"]);
    const source = parse(text);
    if (!source.doc.childCount) continue;
    const writer = new Writer(tools, source.doc, source);
    const now = [...source.doc.children];
    for (let i = 0; i < 4; i++) {
      const at = any(now.length);
      const kind = any(6);
      if (kind < 2 && now[at]?.isTextblock) add(at, pick(words))(now);
      else if (kind < 4 && now.length > 1) {
        const [gone] = now.splice(at, 1);
        if (kind === 3) now.splice(any(now.length + 1), 0, gone!);
      } else now.splice(at, 0, ...blocks(pick(parts)));
      if (!now.length) break;
      const doc = source.doc.copy(Fragment.from(now));
      const out = writer.write(doc);
      if (out === null) whole++;
      else {
        part++;
        assert.equal(meaning(parse(out).doc), meaning(doc), JSON.stringify({ text, out }));
      }
    }
  }
  assert.ok(part > 5 * whole, `${part} in part, ${whole} as a whole`);
});
