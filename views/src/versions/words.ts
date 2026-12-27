/** What each version is called. No DOM, so words.test.ts covers it. */
import { agentName } from "../shared/agents.ts";
import { personName, when } from "../shared/words.ts";
import type { Version } from "./data.ts";

/** Why this version was kept. A copy made before a change is named after that change. */
export function reason({ label, change }: Version, everyone: string[]): string {
  if (change) {
    const who = change.agent ? agentName(change.agent) : personName(change.author, everyone);
    if (change.operation === "revert") return `Before ${who} restored a version`;
    if (change.operation === "copy") return `Before ${who} copied another page over it`;
    if (change.operation.startsWith("file.") && change.path) return `Before ${who} changed ${change.path}`;
    return `Before ${who} replaced the page`;
  }
  // What the hub names its own copies. A person can use the same names, and
  // then the version still is what a copy with that name would be.
  if (label === "prerevert") return "Before a version was restored";
  if (label === "precopy") return "Before another page was copied over it";
  return label ? `Saved as "${label}"` : "Saved";
}

/** "At 16:48" for today, "On 22 Dec, 19:05" for a day before. */
export function at(iso: string, now: Date, locale?: string, timeZone?: string): string {
  const time = when(iso, now, locale, timeZone);
  // when() names the day only for another day than the one it is told is today.
  return `${time === when(iso, new Date(iso), locale, timeZone) ? "At" : "On"} ${time}`;
}
