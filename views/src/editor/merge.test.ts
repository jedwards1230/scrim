import assert from "node:assert/strict";
import { test } from "node:test";
import { builtOn, merge } from "./merge.ts";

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

test("the break at the end of a file is not a line of it", () => {
  assert.deepEqual(merge("# A\n\nlast\n", "# A\n\nlast\n\nNEW\n", "# B\n\nlast"), { text: "# B\n\nlast\n\nNEW", clashes: [] });
  assert.equal(merge("a\nb", "A\nb\n", "a\nb\n\nc").text, "A\nb\n\nc\n");
});

test("the same paragraph added by both is there once, whatever else they changed", () => {
  const doc = (...parts: string[]) => `${parts.join("\n\n")}\n`;
  assert.deepEqual(merge(doc("p1", "p4", "z"), doc("P1", "p4", "foo", "z"), doc("p1", "p4", "foo", "z")), { text: doc("P1", "p4", "foo", "z"), clashes: [] });
  // Next to a line the other one changed, it is for the person to look at.
  const beside = [doc("p1", "p4", "z"), doc("p1", "p4", "foo", "z"), doc("p1", "P4", "foo", "z")] as const;
  assert.deepEqual(merge(...beside).clashes, [{ mine: "p4\n\nfoo", theirs: "P4\n\nfoo" }]);
  assert.equal(merge(...beside, "theirs").text, beside[2]);
});

test("no line anybody wrote is lost or doubled, but for a clash", () => {
  let seed = 7;
  const random = (n: number) => (seed = (seed * 48271) % 2147483647) % n;
  let clean = 0;
  for (let run = 0; run < 3000; run++) {
    const base = Array.from({ length: 6 }, (_, i) => `p${i}`);
    const side = (name: string) => {
      const text = [...base];
      for (let i = random(3); i >= 0; i--) text.splice(random(text.length + 1), random(2), `${name}${i} ${random(1000)}`);
      return text;
    };
    const [mine, theirs] = [side("mine"), side("theirs")];
    const { text, clashes } = merge(base.join("\n\n"), mine.join("\n\n"), theirs.join("\n\n"));
    if (clashes.length) continue;
    clean++;
    const lines = text.split("\n");
    for (const line of new Set([...mine, ...theirs].filter((line) => !base.includes(line)))) {
      assert.equal(lines.filter((other) => other === line).length, 1, JSON.stringify({ line, mine, theirs, text }));
    }
  }
  assert.ok(clean > 500, `${clean} runs without a clash`);
});

test("whether a text was written with another in front", () => {
  assert.equal(builtOn("a\nz", "a\nfoo\nz", "a\nfoo\nmore\nz"), true);
  assert.equal(builtOn("a\nz", "a\nfoo\nz", "a\nz\nmore"), false);
  assert.equal(builtOn("a\nz", "a\nfoo\nz", "a\nfoo!\nz"), false);
  assert.equal(builtOn("a\nb\nz", "a\nz", "a\nz\nmore"), false, "nothing added that could be there twice");
});
