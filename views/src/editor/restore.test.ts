import assert from "node:assert/strict";
import { test } from "node:test";
import { fromMarkdown } from "mdast-util-from-markdown";
import { restore } from "./restore.ts";

/** What a text says, without where it says it. */
const meaning = (text: string) => JSON.stringify(fromMarkdown(text), (key, value) => (key === "position" ? undefined : value));
const same = (a: string, b: string) => meaning(a) === meaning(b);
const put = (source: string, written: string) => restore(source, written, same);

test("a paragraph keeps its spelling around an edit", () => {
  for (const [source, written, want] of [
    ["See [[Some Page]] now", "See \\[\\[Some Page]] now!", "See [[Some Page]] now!"],
    ["> [!WARNING]\n> Careful", "> \\[!WARNING]\n> Careful!", "> [!WARNING]\n> Careful!"],
    ["$a_1 * b_2$ is", "$a_1 \\* b_2$ was", "$a_1 * b_2$ was"],
    ["$\\{a\\}$ and", "${a}$ and more", "$\\{a\\}$ and more"],
    ["a&nbsp;b &copy; c", "a\u00a0b © c!", "a&nbsp;b &copy; c!"],
    ["a \\[\\[b]] c", "a \\[\\[b]] c!", "a \\[\\[b]] c!"],
  ] as const) assert.equal(put(source, written), want);
});

test("what is new is escaped only where markdown needs it", () => {
  assert.equal(put("a\n", "a\n\n\\[\\[New page]] and !\\[\\[pic.png]]\n"), "a\n\n[[New page]] and ![[pic.png]]\n");
  assert.equal(put("a\n", "a\n\n> \\[!NOTE]\n> b\n"), "a\n\n> [!NOTE]\n> b\n");
  assert.equal(put("a\n", "a\n\n2 \\* 3 and \\*not this\\*\n"), "a\n\n2 * 3 and \\*not this\\*\n");
});

test("an escape that has a meaning stays", () => {
  assert.equal(put("2 * 3 * 4", "2\\*3\\*4"), "2\\*3\\*4", "without the spaces it would be emphasis");
  assert.equal(put("[a]\n\n[a]: https://example.com", "\\[a] b\n\n[a]: https://example.com"), "\\[a] b\n\n[a]: https://example.com", "it would be a link");
  assert.equal(put("```\na = [\n\nb\n```", "```\na = \\[\n\nb\n```"), "```\na = \\[\n\nb\n```", "a backslash typed in code");
});
