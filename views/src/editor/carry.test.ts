import assert from "node:assert/strict";
import { test } from "node:test";
import { Schema, type Node } from "@milkdown/kit/prose/model";
import { EditorState, TextSelection } from "@milkdown/kit/prose/state";
import { carry } from "./carry.ts";

const schema = new Schema({
  nodes: {
    doc: { content: "block+" },
    paragraph: { group: "block", content: "text*" },
    heading: { group: "block", content: "text*", attrs: { id: { default: "" }, level: { default: 1 } } },
    bullet_list: { group: "block", content: "list_item+" },
    list_item: { content: "paragraph block*", attrs: { label: { default: "•" } } },
    text: {},
  },
  marks: { strong: {} },
});

// "# a" is a heading, "* a|b" a list, anything else a paragraph.
const block = (line: string): Node => {
  const words = (text: string) => (text ? [schema.text(text)] : []);
  if (line.startsWith("* ")) return schema.node("bullet_list", null, line.slice(2).split("|").map((item) => schema.node("list_item", null, [schema.node("paragraph", null, words(item))])));
  if (line.startsWith("#")) return schema.node("heading", { level: line.indexOf(" ") }, words(line.slice(line.indexOf(" ") + 1)));
  return schema.node("paragraph", null, words(line));
};
const doc = (...lines: string[]) => schema.node("doc", null, lines.map(block));

/** Types at the cursor, ^ on screen, after a change from elsewhere. */
function typed(screen: string[], now: string[], next: string[]): string {
  const drawn = doc(...screen);
  let at = 0;
  drawn.descendants((node, pos) => void (node.isText && node.text!.includes("^") && (at = pos + node.text!.indexOf("^"))));
  let state = EditorState.create({ doc: drawn });
  state = state.apply(state.tr.delete(at, at + 1));
  state = state.apply(state.tr.setSelection(TextSelection.create(state.doc, at)));
  state = state.apply(carry(state, doc(...now), doc(...next)));
  return JSON.stringify(state.apply(state.tr.insertText("^")).doc.toJSON());
}
const check = (screen: string[], now: string[], next: string[], want: string[]) => assert.equal(typed(screen, now, next), JSON.stringify(doc(...want).toJSON()));

test("the cursor stays in what is being typed", () => {
  const [now, screen] = [["# P", "First.", "Last. I was"], ["# P", "First.", "Last. I was ^"]];
  check(screen, now, ["# P", "First.", "Agent.", "Last. I was"], ["# P", "First.", "Agent.", "Last. I was ^"]);
  check(screen, now, ["# P", "First.", "Last. I was", "Agent."], ["# P", "First.", "Last. I was ^", "Agent."]);
  check(screen, now, ["# Q", "Last. I was"], ["# Q", "Last. I was ^"]);
  check(screen, now, ["## P", "First.", "* a|b", "Last. I was"], ["## P", "First.", "* a|b", "Last. I was ^"]);
  check(screen, now, ["# P", "First.", "Agent.", "The last. I was"], ["# P", "First.", "Agent.", "The last. I was ^"]);
  check(screen, now, ["# P", "First.", "Last. I was here"], ["# P", "First.", "Last. I was here ^"]);
  check(["a", "* one|two ^|three"], ["a", "* one|two|three"], ["a", "* one|new|two|three!"], ["a", "* one|new|two ^|three!"]);
  check(["a", "* one|two ^"], ["a", "* one|two"], ["a", "New.", "* one!|two"], ["a", "New.", "* one!|two ^"]);
});

test("the cursor goes along when its paragraph is moved", () => {
  check(["a", "b ^", "c", "d"], ["a", "b", "c", "d"], ["a", "c", "d", "b"], ["a", "c", "d", "b ^"]);
  check(["a", "* b|c|d ^", "e"], ["a", "* b|c|d", "e"], ["a", "* d|b|c", "e"], ["a", "* d ^|b|c", "e"]);
});

test("the cursor doesn't go to another copy of its line", () => {
  check(["S w", "O", "S w^"], ["S w", "O", "S w"], ["S w", "O", "S done"], ["S w", "O", "S done^"]);
  check(["a b c", "O", "a b c ^"], ["a b c", "O", "a b c"], ["a b c", "O", "a b d"], ["a b c", "O", "a b d ^"]);
  check(["S w ^", "O", "S w"], ["S w", "O", "S w"], ["S done", "O", "S w"], ["S done ^", "O", "S w"]);
  check(["* x y|O|x y ^"], ["* x y|O|x y"], ["* x y|O|x z"], ["* x y|O|x z ^"]);
});

test("a new empty paragraph stays", () => {
  check(["First.", "Last.", "^"], ["First.", "Last."], ["Agent.", "First.", "Last."], ["Agent.", "First.", "Last.", "^"]);
  check(["First.", "Last.", "^"], ["First.", "Last."], ["First.", "Last.", "Agent."], ["First.", "Last.", "Agent.", "^"]);
  check(["First.", "^", "Last."], ["First.", "Last."], ["First.", "Agent.", "Last!"], ["First.", "Agent.", "^", "Last!"]);
});

test("when both can't be had, the change is made", () => {
  check(["First.", "Last ^"], ["First.", "Last"], ["First."], ["First.^"]);
  check(["a", "b ^"], ["a", "b"], ["* c"], ["* c^"]);
});

test("whatever changes around it, the cursor stays in its line", () => {
  let seed = 7;
  const random = (n: number) => (seed = (seed * 48271) % 0x7fffffff) % n;
  const line = () => ["", "# ", "## ", "* one|", "* "][random(5)]! + `w${random(9)} w${random(9)}`;
  for (let i = 0; i < 3000; i++) {
    const [above, below] = [0, 0].map(() => Array.from({ length: random(4) }, line)) as [string[], string[]];
    const change = (lines: string[]) =>
      lines.flatMap((text) => [[text], [text], [], [line(), text], [text, line()], [`${text} more`], [line()]][random(7)]!);
    const [over, under] = [change(above), change(below)];
    const inList = random(2);
    const [more, less] = [["", "new|"][random(2)]!, ["", "|new"][random(2)]!];
    const mine = (text: string) => (inList ? `* ${text}` : text);
    const theirs = (text: string) => (inList ? `* ${more}${text}${less}` : text);
    check([...above, mine("my own words ^"), ...below], [...above, mine("my own words"), ...below], [...over, theirs("my own words"), ...under], [...over, theirs("my own words ^"), ...under]);
  }
});
