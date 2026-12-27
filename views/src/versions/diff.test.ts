import assert from "node:assert/strict";
import { test } from "node:test";
import { changes, fitting, rows, type Row } from "./diff.ts";

const lines = (text: string) => (text ? text.split("") : []);
const show = (row: Row) => (row.kind === "gap" ? "..." : row.kind === "missing" ? `(${row.count})` : row.kind === "changed" ? `[${row.text}]` : row.text);

/** Rebuilds the new text from the old one and the changes. */
function apply(a: string[], b: string[]): string[] {
  const out: string[] = [];
  let at = 0;
  for (const { oldFrom, oldTo, newFrom, newTo } of changes(a, b)) {
    out.push(...a.slice(at, oldFrom), ...b.slice(newFrom, newTo));
    at = oldTo;
  }
  return [...out, ...a.slice(at)];
}

test("changes turn the old text into the new one", () => {
  for (const [a, b] of [["", ""], ["", "ab"], ["ab", ""], ["abc", "abc"], ["abcabba", "cbabac"], ["abcdef", "abXdYYef"], ["aaaa", "aa"], ["xay", "bac"]] as const) {
    assert.deepEqual(apply(lines(a), lines(b)), lines(b), `${a} to ${b}`);
  }
  // The same, for many texts nobody picked. A fixed seed, so a failure repeats.
  let seed = 7;
  const random = (below: number) => (seed = (seed * 48271) % 2147483647) % below;
  for (let n = 0; n < 500; n++) {
    const [a, b] = [random(12), random(12)].map((length) => Array.from({ length }, () => "abc"[random(3)]!)) as [string[], string[]];
    assert.deepEqual(apply(a, b), b, `${a.join("")} to ${b.join("")}`);
  }
});

test("lines that stayed are not called changed", () => {
  assert.deepEqual(changes(lines("abc"), lines("abc")), []);
  assert.deepEqual(changes(lines("abcde"), lines("aXcde")), [{ oldFrom: 1, oldTo: 2, newFrom: 1, newTo: 2 }]);
  assert.equal(changes(lines("abcdefg"), lines("aXcdeYg")).length, 2);
});

test("texts too far apart are one change, quickly", () => {
  const a = Array.from({ length: 20_000 }, (_, i) => `old ${i}`);
  const b = Array.from({ length: 20_000 }, (_, i) => `new ${i}`);
  assert.deepEqual(changes(["same", ...a], ["same", ...b]), [{ oldFrom: 1, oldTo: 20_001, newFrom: 1, newTo: 20_001 }]);
});

test("each side shows its own lines and a little around them", () => {
  const [a, b] = [lines("abcdefghijkl"), lines("abcXefghijkYYl")];
  const found = changes(a, b);
  assert.deepEqual(rows("old", a, b, found).map(show), ["...", "b", "c", "[d]", "e", "f", "...", "j", "k", "(2)", "l"]);
  assert.deepEqual(rows("new", a, b, found).map(show), ["...", "b", "c", "[X]", "e", "f", "...", "j", "k", "[Y]", "[Y]", "l"]);
  assert.deepEqual(rows("old", [], ["a"], changes([], ["a"])).map(show), ["(1)"]);
});

test("a huge file and a huge line stay small", () => {
  const many = Array.from({ length: 5000 }, (_, i) => `${i}`);
  const shown = rows("new", [], many, changes([], many));
  assert.equal(shown.length, 201);
  assert.equal(shown.at(-1)!.kind, "gap");

  const [before, after] = [`${"x".repeat(5000)}old${"y".repeat(5000)}`, `${"x".repeat(5000)}new${"y".repeat(5000)}`];
  const [row] = rows("new", [before], [after], changes([before], [after]));
  assert.ok(row?.kind === "changed" && row.text.length < 250 && row.text.includes("new"), "shows where the line changed");
});

test("a comparison starts with what fits without scrolling", () => {
  const same = (text: string): Row => ({ kind: "same", text });
  assert.equal(fitting([same("a"), { kind: "gap" }]), 2);
  assert.equal(fitting(Array.from({ length: 30 }, () => same("a"))), 10);
  assert.equal(fitting([same("x".repeat(200)), same("x".repeat(200))]), 1);
  assert.equal(fitting([same("x".repeat(900))]), 1);
});
