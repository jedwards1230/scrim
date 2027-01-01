/** The show_canvas result. */
import { isFields, text } from "../shared/fields.ts";
import type { CallToolResult } from "../shared/host.ts";

export type Kind = "user" | "group" | "everyone" | "link";
export type Role = "viewer" | "commenter" | "contributor" | "editor";

export interface Grant {
  kind: Kind;
  role: Role;
  /** The address of a user or the name of a group. */
  target: string;
  /** Names a share link. It isn't the secret in the link. */
  linkId: string;
  /** Nobody has signed in with this address yet. */
  pending: boolean;
}

export interface Card {
  id: string;
  title: string;
  description: string;
  /** "" when it isn't a web address. */
  url: string;
  icon: string;
  modifiedAt: string;
  /** When the server put this together. */
  asOf: string;
  owner: string;
  isOwner: boolean;
  canShare: boolean;
  /** False on a hub without sign-in, where sharing changes nothing. */
  enforced: boolean;
  /** Null when this person may not see who else can open the canvas. */
  grants: Grant[] | null;
}

const isKind = (value: unknown): value is Kind => value === "user" || value === "group" || value === "everyone" || value === "link";
function roleOf(kind: Kind, value: unknown): Role {
  if (kind === "link") return "viewer";
  if (value === "contributor" && (kind === "user" || kind === "group")) return value;
  return value === "commenter" || value === "editor" ? value : "viewer";
}

export function webAddress(value: unknown): string {
  const address = text(value);
  return URL.canParse(address) && /^https?:$/.test(new URL(address).protocol) ? address : "";
}

/** Returns null when the result isn't one of show_canvas. */
export function parseCard(result: CallToolResult): Card | null {
  const data = result.structuredContent;
  if (!isFields(data) || !text(data.id)) return null;
  const grants = Array.isArray(data.grants)
    ? data.grants.filter(isFields).flatMap((grant): Grant[] =>
        isKind(grant.kind) ? [{ kind: grant.kind, role: roleOf(grant.kind, grant.role), target: text(grant.target), linkId: text(grant.link_id), pending: grant.pending === true }] : [],
      )
    : null;
  return {
    id: text(data.id),
    title: text(data.title) || text(data.id),
    description: text(data.description),
    url: webAddress(data.url),
    icon: text(data.icon),
    modifiedAt: text(data.modified_at),
    asOf: text(data.as_of),
    owner: text(data.owner),
    isOwner: data.is_owner === true,
    canShare: data.can_share === true,
    enforced: data.enforced === true,
    grants,
  };
}

/** The whole address of a share link just made, or "" if the answer held no secret. */
export function linkFrom(result: CallToolResult, url: string): string {
  const secret = isFields(result.structuredContent) ? text(result.structuredContent.link_secret) : "";
  if (!secret || !url) return "";
  const link = new URL(url);
  link.searchParams.set("k", secret);
  return link.href;
}
