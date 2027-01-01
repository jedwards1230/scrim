import assert from "node:assert/strict";
import { test } from "node:test";
import { linkFrom, parseCard, webAddress, type Card, type Grant } from "./data.ts";
import { access, addressFrom, roleNote, targetInSentence, targetName } from "./words.ts";

const grant = (kind: Grant["kind"], target = "", fields: Partial<Grant> = {}): Grant => ({ kind, target, role: "viewer", linkId: "", pending: false, ...fields });
const card = (fields: Partial<Card>): Card => ({
  id: "plan", title: "Plan", description: "", url: "https://scrim.example/c/plan/", icon: "", modifiedAt: "", asOf: "", owner: "ines@example.com", isOwner: true, canShare: true, enforced: true, grants: [], ...fields,
});
const mara = grant("user", "mara@example.com");

test("who can open the page is said in one sentence", () => {
  const says = (fields: Partial<Card>) => access(card(fields));
  assert.equal(says({}), "Only you can open this page.");
  assert.equal(says({ grants: [mara, grant("group", "household")] }), "You, mara and the household group can open this page.");
  assert.equal(says({ grants: [grant("link"), grant("link"), grant("everyone")] }), "You, everyone who signs in and anyone with the link can open this page.");
  assert.equal(says({ isOwner: false, grants: [mara] }), "ines and mara can open this page.");
  assert.equal(says({ isOwner: false }), "Only ines can open this page.");
  assert.equal(says({ grants: [mara, grant("user", "mara@example.org")] }), "You, mara (example.com) and mara (example.org) can open this page.");
});

test("a long list is cut short, but not the grants that let in strangers", () => {
  const many = ["a", "b", "c", "d", "e", "f"].map((name) => grant("user", `${name}@example.com`));
  assert.equal(access(card({ grants: [grant("link"), ...many] })), "You, a, b, c, 3 more and anyone with the link can open this page.");
});

test("nothing is claimed that the hub didn't say", () => {
  assert.equal(access(card({ isOwner: false, grants: null })), "ines shares this page with you.");
  assert.equal(access(card({ isOwner: false, grants: null, owner: "admin" })), "This page is shared with you.");
  assert.match(access(card({ isOwner: false, owner: "admin" })), /^No one who signs in/);
  assert.equal(access(card({ isOwner: false, owner: "admin", grants: [grant("everyone")] })), "Everyone who signs in can open this page.");
  assert.match(access(card({ enforced: false })), /^Anyone who can reach this hub/);
});

test("each grant is named in a line and in a sentence", () => {
  assert.deepEqual([mara, grant("group", "household"), grant("everyone"), grant("link")].map((to) => targetName(to, [])), ["mara", "Everyone in household", "Everyone who signs in", "Anyone with the link"]);
  assert.equal(targetInSentence(grant("group", "Household"), []), "everyone in Household");
  assert.equal(targetInSentence(grant("user", "Mara@example.com"), []), "Mara");
  assert.equal(roleNote(grant("user", "mara@example.com", { role: "editor" })), "Can edit");
  assert.equal(roleNote(grant("user", "mara@example.com", { pending: true })), "Can view after signing in as mara@example.com");
});

test("only a whole email address is taken for a person", () => {
  assert.equal(addressFrom(" mara@example.com "), "mara@example.com");
  for (const typed of ["", "mara", "mara@", "@example.com", "mara@example.com, theo@example.com"]) assert.equal(addressFrom(typed), null, typed);
});

test("a result is read field by field", () => {
  const read = (structuredContent?: Record<string, unknown>) => parseCard({ content: [], structuredContent });
  assert.equal(read(), null);
  assert.equal(read({ canvases: [] }), null);
  const bare = read({ id: "plan", url: "javascript:alert(1)", grants: [{ kind: "robot" }, "x", { kind: "link", role: "boss", link_id: "b7" }] })!;
  assert.equal(bare.title, "plan");
  assert.equal(bare.url, "");
  assert.equal(bare.canShare, false);
  assert.deepEqual(bare.grants, [grant("link", "", { linkId: "b7" })]);
  assert.equal(read({ id: "plan" })!.grants, null);
  const contributions = read({ id: "plan", grants: [{ kind: "group", target: "staff", role: "contributor" }, { kind: "everyone", role: "contributor" }] })!.grants!;
  assert.deepEqual(contributions.map(roleNote), ["Can contribute shared data", "Can view"]);
  assert.equal(webAddress("https://scrim.example/c/plan/"), "https://scrim.example/c/plan/");
});

test("a share link carries the secret as ?k=", () => {
  const made = (link_secret?: string) => linkFrom({ content: [], structuredContent: { link_secret } }, "https://scrim.example/c/plan/");
  assert.equal(made("a+b/c"), "https://scrim.example/c/plan/?k=a%2Bb%2Fc");
  assert.equal(made(), "");
});
