import assert from "node:assert/strict";
import { test } from "node:test";
import { ago, MISSING, personName, when, whyNot } from "./words.ts";

test("a person is named without the full address", () => {
  const people = ["mara@example.com", "theo.b@example.com", "Hub administrator"];
  assert.equal(personName("mara@example.com", people), "mara");
  assert.equal(personName("theo.b@example.com", people), "theo.b");
  assert.equal(personName("Hub administrator", people), "Hub administrator");
  assert.equal(personName("Account 0f3a", people), "Account 0f3a");
  assert.equal(personName("", people), "Someone");
});

test("the domain comes back only to tell two people apart", () => {
  const people = ["mara@example.com", "Mara@example.org", "MARA@EXAMPLE.COM"];
  assert.equal(personName("mara@example.com", people), "mara (example.com)");
  assert.equal(personName("Mara@example.org", people), "Mara (example.org)");
  assert.equal(personName("mara@example.com", ["mara@example.com", "MARA@EXAMPLE.COM"]), "mara");
});

test("a time says no more than it needs to", () => {
  const now = new Date("2026-12-26T21:00:00Z");
  const at = (iso: string, locale = "en-GB", zone = "UTC") => when(iso, now, locale, zone);
  assert.equal(at("2026-12-26T16:02:00Z"), "16:02");
  assert.equal(at("2026-12-22T19:05:00Z"), "22 Dec, 19:05");
  assert.equal(at("2025-12-26T16:02:00Z"), "26 Dec 2025");
  // Already the 27th there, so the 26th is not "today".
  assert.equal(at("2026-12-26T09:00:00Z", "en-GB", "Asia/Tokyo"), "26 Dec, 18:00");
  assert.equal(at("yesterday"), "");
  assert.notEqual(at("2026-12-26T16:02:00Z", "not a locale", "Nowhere/City"), "");
});

test("how long ago is told in the words a person would use", () => {
  const now = new Date("2026-12-26T21:00:00Z");
  const at = (iso: string, zone = "UTC") => ago(iso, now, "en-GB", zone);
  assert.equal(at("2026-12-26T20:59:30Z"), "just now");
  assert.equal(at("2026-12-26T21:00:20Z"), "just now"); // The two clocks need not agree.
  assert.equal(at("2026-12-26T20:55:00Z"), "5 min ago");
  assert.equal(at("2026-12-26T16:02:00Z"), "today, 16:02");
  assert.equal(at("2026-12-25T01:00:00Z"), "yesterday");
  assert.equal(at("2026-12-26T09:00:00Z", "Asia/Tokyo"), "yesterday");
  assert.equal(at("2026-12-22T19:05:00Z"), "22 Dec");
  assert.equal(at("2025-12-26T16:02:00Z"), "26 Dec 2025");
  assert.equal(at("whenever"), "");
  assert.equal(ago("2026-01-01T09:00:00Z", new Date("2026-01-02T09:00:00Z"), "en-GB", "UTC"), "yesterday");
  assert.equal(ago("2025-12-31T09:00:00Z", new Date("2026-01-01T09:00:00Z"), "en-GB", "UTC"), "yesterday");
});

test("why something can't be shown is told without the server's own words", () => {
  for (const message of ["canvas not found: plan", "hub responded 404: not found", 'canvas: invalid id: "../x" (must match ^[a-z]+$)']) assert.equal(whyNot(message, "the page"), MISSING);
  for (const message of ["hub responded 502: bad gateway", "dial tcp: lookup hub: host not found", ""]) assert.equal(whyNot(message, "the page"), "Couldn't load the page.");
});
