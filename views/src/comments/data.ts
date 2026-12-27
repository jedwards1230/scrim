/** The comment tools' result, checked field by field: a host hands it over as is. */
import type { CallToolResult } from "../shared/host.ts";

export interface Message {
  id: string;
  body: string;
  author: string;
  agent: string;
  version: string;
  createdAt: string;
}

export interface Anchor {
  page: string;
  selector: string;
}

export interface Thread {
  id: string;
  resolved: boolean;
  canResolve: boolean;
  anchor: Anchor | null;
  /** Never empty. The first one started the thread. */
  messages: Message[];
}

export interface Comments {
  /** When the server put this together; list_comments leaves it out. */
  asOf: string;
  version: string;
  canComment: boolean;
  threads: Thread[];
}

type Fields = Record<string, unknown>;
const isFields = (value: unknown): value is Fields => typeof value === "object" && value !== null && !Array.isArray(value);
const text = (value: unknown) => (typeof value === "string" ? value : "");

function structured(result: CallToolResult): unknown {
  if (isFields(result.structuredContent)) return result.structuredContent;
  // A host may pass on the text alone: a warning line, then the same JSON.
  for (const block of result.content ?? []) {
    if (block.type !== "text") continue;
    try {
      return JSON.parse(block.text.slice(block.text.indexOf("\n") + 1));
    } catch {
      return undefined;
    }
  }
  return undefined;
}

/** Returns null when the result isn't one of the comment tools'. */
export function parseComments(result: CallToolResult): Comments | null {
  const data = structured(result);
  if (!isFields(data) || !Array.isArray(data.threads) || !text(data.version)) return null;
  const threads = data.threads.filter(isFields).map((thread): Thread => {
    const anchor = isFields(thread.anchor) && text(thread.anchor.selector) ? { page: text(thread.anchor.page), selector: text(thread.anchor.selector) } : null;
    const messages = (Array.isArray(thread.messages) ? thread.messages : []).filter(isFields).map((message) => ({
      id: text(message.id),
      body: text(message.body),
      author: text(message.author),
      agent: text(message.agent),
      version: text(message.version),
      createdAt: text(message.created_at),
    }));
    return { id: text(thread.id), resolved: thread.resolved === true, canResolve: thread.can_resolve === true, anchor, messages };
  });
  return { asOf: text(data.as_of), version: text(data.version), canComment: data.can_comment === true, threads: threads.filter((thread) => thread.id && thread.messages.length > 0) };
}
