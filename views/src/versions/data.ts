/** show_versions' result, checked field by field: a host hands it over as is. */
import { isFields, text } from "../shared/fields.ts";
import type { CallToolResult } from "../shared/host.ts";

export interface Version {
  name: string;
  timestamp: string;
  label: string;
  /** Only on the copies the hub makes before a change, and only for those who may edit. */
  change: { operation: string; path: string; base: string; result: string; author: string; agent: string } | null;
}

export interface Versions {
  id: string;
  title: string;
  /** When the server put this together. */
  asOf: string;
  /** Of the live files; a restore names it, so it can't replace a page nobody saw. */
  version: string;
  file: string;
  fileCount: number;
  total: number;
  /** Whether this person may see older versions. If not, none are listed. */
  canEdit: boolean;
  canRestore: boolean;
  /** Newest first. */
  versions: Version[];
}

const count = (value: unknown) => (typeof value === "number" && value >= 0 ? value : 0);

/** Returns null when the result isn't show_versions'. */
export function parseVersions(result: CallToolResult): Versions | null {
  const data = result.structuredContent;
  if (!isFields(data) || !Array.isArray(data.snapshots) || !text(data.id)) return null;
  const versions = data.snapshots.filter(isFields).map((entry): Version => {
    const { revision } = entry;
    const actor = isFields(revision) && isFields(revision.actor) ? revision.actor : {};
    return {
      name: text(entry.name),
      timestamp: text(entry.timestamp),
      label: text(entry.label),
      change: isFields(revision) ? { operation: text(revision.operation), path: text(revision.path), base: text(revision.base), result: text(revision.result), author: text(actor.author), agent: text(actor.agent) } : null,
    };
  });
  return {
    id: text(data.id),
    title: text(data.title) || text(data.id),
    asOf: text(data.as_of),
    version: text(data.version),
    file: text(data.file),
    fileCount: count(data.file_count),
    total: count(data.total),
    canEdit: data.can_edit === true,
    canRestore: data.can_restore === true,
    versions: versions.filter(({ name }) => name),
  };
}
