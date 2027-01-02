/** How access is put into words. No DOM, so words.test.ts covers it. */
import { personName } from "../shared/words.ts";
import type { Card, Grant, Role } from "./data.ts";

/** The hub's label for its own admin token, which is no person. */
const HUB = "admin";
const MOST_NAMED = 4;

export const ROLE: Record<Role, string> = { viewer: "Can view", commenter: "Can comment", contributor: "Can contribute shared data", editor: "Can edit" };

export function everyoneIn(card: Card): string[] {
  return [card.owner, ...(card.grants ?? []).filter((grant) => grant.kind === "user").map((grant) => grant.target)];
}

/** Who a grant is for, at the start of a line. */
export function targetName(grant: Pick<Grant, "kind" | "target">, people: string[]): string {
  if (grant.kind === "everyone") return "Everyone who signs in";
  if (grant.kind === "link") return "Anyone with the link";
  return grant.kind === "group" ? `Everyone in ${grant.target}` : personName(grant.target, people);
}

/** The same, inside a sentence. */
export function targetInSentence(grant: Pick<Grant, "kind" | "target">, people: string[]): string {
  const name = targetName(grant, people);
  return grant.kind === "user" ? name : name[0]!.toLowerCase() + name.slice(1);
}

export function roleNote(grant: Grant): string {
  return grant.pending ? `${ROLE[grant.role]} after signing in as ${grant.target}` : ROLE[grant.role];
}

export function andList(items: string[]): string {
  return items.length < 2 ? items.join("") : `${items.slice(0, -1).join(", ")} and ${items.at(-1)}`;
}

/** Who can open the page, in one sentence. */
export function access(card: Card): string {
  if (!card.enforced) return "Anyone who can reach this hub can open this page, because the hub has no sign-in.";
  const people = everyoneIn(card);
  const owner = card.owner === HUB ? "" : card.owner;
  if (!card.grants) return owner ? `${personName(owner, people)} shares this page with you.` : "This page is shared with you.";

  const named = card.grants.filter((grant) => grant.kind === "user" || grant.kind === "group");
  const names = named.filter((grant) => !(grant.kind === "user" && grant.target === owner)).map((grant) => (grant.kind === "group" ? `the ${grant.target} group` : personName(grant.target, people)));
  const has = (kind: Grant["kind"]) => card.grants!.some((grant) => grant.kind === kind);
  const more = names.length > MOST_NAMED ? names.length - MOST_NAMED + 1 : 0;
  const who = [
    card.isOwner ? "You" : owner && personName(owner, people),
    ...(more ? [...names.slice(0, MOST_NAMED - 1), `${more} more`] : names),
    has("everyone") && "everyone who signs in", // Never among the "more": it matters most.
    has("link") && "anyone with the link",
  ].filter((name): name is string => Boolean(name));

  if (who.length === 0) return "No one who signs in can open this page yet. It belongs to the hub, not to a person.";
  if (who.length === 1 && (card.isOwner || owner)) return `Only ${card.isOwner ? "you" : who[0]} can open this page.`;
  const sentence = `${andList(who)} can open this page.`;
  return owner || card.isOwner ? sentence : sentence[0]!.toUpperCase() + sentence.slice(1);
}

/** Null for an address the hub could never match to a person. */
export function addressFrom(typed: string): string | null {
  const address = typed.trim();
  return /^[^\s@]+@[^\s@]+$/.test(address) ? address : null;
}
