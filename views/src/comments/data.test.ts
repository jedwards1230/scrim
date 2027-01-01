import assert from "node:assert/strict";
import { test } from "node:test";
import { parseComments } from "./data.ts";

const page = {
  version: "v2",
  can_comment: true,
  can_manage: false,
  threads: [{ id: "t1", resolved: false, can_resolve: true, anchor: { page: "", selector: "body > h1:nth-of-type(1)" }, messages: [{ id: "t1", body: "Hi", suggested_label: "In review", author: "mara@example.com", version: "v1", created_at: "2026-12-26T16:02:00Z", can_delete: false }] }],
};

test("reads the structured result, and the text when that is all there is", () => {
  const structured = parseComments({ content: [], structuredContent: page });
  assert.equal(structured?.threads[0]?.messages[0]?.body, "Hi");
  assert.equal(structured?.threads[0]?.messages[0]?.suggestedLabel, "In review");
  assert.equal(structured?.canComment, true);
  assert.deepEqual(parseComments({ content: [{ type: "text", text: `A warning.\n${JSON.stringify(page)}` }] }), structured);
});

test("an answer of another shape is refused, not guessed at", () => {
  assert.equal(parseComments({ content: [] }), null);
  assert.equal(parseComments({ content: [{ type: "text", text: "not JSON" }] }), null);
  assert.equal(parseComments({ content: [], structuredContent: { version: "v1" } }), null);
  assert.equal(parseComments({ content: [], structuredContent: { threads: [] } }), null);
});

test("permissions are off unless the hub says so", () => {
  const data = parseComments({ content: [], structuredContent: { version: "v1", can_comment: "yes", threads: [{ id: "t", can_resolve: 1, messages: [{ body: "Hi" }] }, { id: "empty", messages: [] }, null] } });
  assert.equal(data?.canComment, false);
  assert.equal(data?.threads.length, 1);
  assert.equal(data?.threads[0]?.canResolve, false);
  assert.equal(data?.threads[0]?.messages[0]?.suggestedLabel, "");
});
