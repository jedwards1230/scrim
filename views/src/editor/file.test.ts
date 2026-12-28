import assert from "node:assert/strict";
import { test } from "node:test";
import { decode, splitFront } from "./file.ts";

const bytes = (text: string) => new TextEncoder().encode(text).buffer;
const text = (data: Uint8Array) => new TextDecoder("utf-8", { ignoreBOM: true }).decode(data);
const edit = (from: string, change: (plain: string) => string) => {
  const file = decode(bytes(from))!;
  return text(file.encode(change(file.text)));
};

test("an untouched file keeps its bytes", () => {
  for (const source of ["", "a", "a\n", "a\r\nb\r\n", "a\r\nb\nc\r\n", "\uFEFFa\r\n", "a\rb\n", "é\u{1F600}\n"]) assert.equal(edit(source, (plain) => plain), source);
});

test("an edited file keeps its line endings", () => {
  assert.equal(edit("a\r\nb\r\nc", (plain) => plain.replace("b", "B\nnew")), "a\r\nB\r\nnew\r\nc");
  assert.equal(edit("a\r\nb\r\nc", (plain) => `${plain}\nd\n`), "a\r\nb\r\nc\r\nd\r\n");
  assert.equal(edit("a\nb\r\nc\nd\n", (plain) => plain.replace("d", "D")), "a\nb\r\nc\nD\n", "a mix stays as it was");
  assert.equal(edit("a\nb\n", (plain) => `${plain}c\n`), "a\nb\nc\n");
});

test("what isn't text can't be opened", () => {
  assert.equal(decode(new Uint8Array([0x61, 0xff, 0x62]).buffer), null);
});

test("front matter is kept apart, and a rule that opens a document isn't one", () => {
  for (const [source, settings, body] of [
    ["---\ntitle: Plan\ntags: [a]\n---\n\n# Plan\n", "title: Plan\ntags: [a]", "# Plan\n"],
    ["---\n# a note\ntitle: x\n---", "# a note\ntitle: x", ""],
    ["---\n\nHello there\n\n---\n", "", "---\n\nHello there\n\n---\n"],
    ["---\ntitle: never closed\n", "", "---\ntitle: never closed\n"],
    ["# Plan\n\n---\na: b\n---\n", "", "# Plan\n\n---\na: b\n---\n"],
  ] as const) {
    const front = splitFront(source);
    assert.equal(front.settings, settings, source);
    assert.equal(front.body, body, source);
    assert.equal(front.open + front.settings + front.close + front.body, source);
  }
});
