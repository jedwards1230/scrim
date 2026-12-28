import assert from "node:assert/strict";
import { test } from "node:test";
import { merge } from "./merge.ts";

const base = "one\ntwo\nthree\nfour\n";

test("changes to different lines are both kept", () => {
  assert.deepEqual(merge(base, "ONE\ntwo\nthree\nfour\n", "one\ntwo\nthree\nFOUR\nfive\n"), { text: "ONE\ntwo\nthree\nFOUR\nfive\n", clashes: [] });
  assert.deepEqual(merge(base, "one\nTWO\nthree\nfour\n", "one\ntwo\nTHREE\nfour\n").text, "one\nTWO\nTHREE\nfour\n", "neighboring lines");
  assert.deepEqual(merge(base, "two\nthree\nfour\n", "one\ntwo\nfour\n").text, "two\nfour\n", "two removals");
});

test("one side alone, or both the same", () => {
  assert.equal(merge(base, base, "other").text, "other");
  assert.equal(merge(base, "other", base).text, "other");
  assert.deepEqual(merge(base, "one\n2\nthree\nfour\n", "one\n2\nthree\nfour!\n"), { text: "one\n2\nthree\nfour!\n", clashes: [] });
});

test("lines both added in one place", () => {
  assert.equal(merge("a\nz", "a\nmine\nz", "a\ntheirs\nz").text, "a\nmine\ntheirs\nz");
  assert.equal(merge("a\nz\nq", "a\nsame\nz\nq", "a\nsame\nz\nQ").text, "a\nsame\nz\nQ", "the same lines once");
  // Two versions of one text are not two texts.
  assert.deepEqual(merge("a\nz", "a\nfoo bar\nz", "a\nfoo\nX\nz"), { text: "a\nfoo bar\nz", clashes: [{ mine: "foo bar", theirs: "foo\nX" }] });
  assert.equal(merge("a\nz", "a\n\nz", "a\n\nz\nq").text, "a\n\nz\nq", "the same blank line once");
});

test("a line both changed is a clash, settled by the preferred side", () => {
  const [mine, theirs] = ["zero\none\nTWO\nthree\nfour\n", "one\n2\nthree\nfour\nfive\n"];
  assert.deepEqual(merge(base, mine, theirs), { text: "zero\none\nTWO\nthree\nfour\nfive\n", clashes: [{ mine: "TWO", theirs: "2" }] });
  assert.equal(merge(base, mine, theirs, "theirs").text, "zero\none\n2\nthree\nfour\nfive\n");
});

test("changing a line the other side removed is a clash", () => {
  assert.deepEqual(merge(base, "one\nTWO\nthree\nfour\n", "one\nthree\nfour\n").clashes, [{ mine: "TWO", theirs: "" }]);
});

test("a large change on one side against a small one on the other", () => {
  const lines = Array.from({ length: 3000 }, (_, i) => `line ${i}`);
  const mine = ["first", ...lines.slice(1)].join("\n");
  const theirs = [...lines.slice(0, 500), ...lines.slice(500).map((line) => `${line}!`)].join("\n");
  const { text, clashes } = merge(lines.join("\n"), mine, theirs);
  assert.equal(clashes.length, 0);
  assert.equal(text, ["first", ...theirs.split("\n").slice(1)].join("\n"));
});
