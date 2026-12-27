import assert from "node:assert/strict";
import { test } from "node:test";
import type { Version } from "./data.ts";
import { at, reason, times } from "./words.ts";

const version = (label: string, change?: Partial<NonNullable<Version["change"]>>): Version => ({
  name: "n",
  timestamp: "2026-12-26T16:48:00Z",
  label,
  change: change ? { operation: "file.write", path: "index.html", base: "v1", result: "v2", author: "theo@example.com", agent: "", ...change } : null,
});

test("a version is named after what happened next", () => {
  const cases: [Version, string][] = [
    [version("prewrite", {}), "Before theo changed index.html"],
    [version("preedit", { operation: "file.edit", path: "css/plan.css", agent: "Device: laptop" }), "Before laptop changed css/plan.css"],
    [version("prewrite", { agent: "OAuth: https://chat.example.com/client.json" }), "Before chat.example.com changed index.html"],
    [version("prepush", { operation: "push", path: "" }), "Before theo replaced the page"],
    [version("precopy", { operation: "copy", path: "" }), "Before theo copied another page over it"],
    [version("prerevert", { operation: "revert", path: "" }), "Before theo restored a version"],
    [version("prerevert"), "Before a version was restored"],
    [version("precopy"), "Before another page was copied over it"],
    [version("for-mara"), 'Saved as "for-mara"'],
    [version(""), "Saved"],
  ];
  for (const [given, want] of cases) assert.equal(reason(given, []), want);
});

test("a time reads right in a sentence", () => {
  const now = new Date("2026-12-26T21:00:00Z");
  assert.equal(at("16:48", "2026-12-26T16:48:00Z", now, "en-GB", "UTC"), "At 16:48");
  assert.equal(at("22 Dec, 19:05", "2026-12-22T19:05:00Z", now, "en-GB", "UTC"), "On 22 Dec, 19:05");
});

test("no two versions are given the same time", () => {
  const said = (...stamps: string[]) => [...times(stamps.map((timestamp, i) => ({ ...version(""), name: String(i), timestamp })), new Date("2026-12-26T21:59:00Z"), "en-GB", "UTC").values()];
  assert.deepEqual(said("2026-12-26T21:58:40Z", "2026-12-26T21:58:03Z", "2026-12-26T21:40:00Z"), ["21:58:40", "21:58:03", "21:40"]);
  assert.deepEqual(said("2026-12-26T21:58:40.9Z", "2026-12-26T21:58:40.1Z", "2026-12-26T21:58:03Z"), ["21:58:40 (2)", "21:58:40 (1)", "21:58:03"]);
  assert.deepEqual(said("2025-12-26T21:58:00Z", "2025-12-26T09:00:00Z"), ["26 Dec 2025, 21:58:00", "26 Dec 2025, 9:00:00"]);
});
