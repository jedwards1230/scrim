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

/**
 * How to say when each version was kept, by name, so that no two read the same:
 * to the minute if that is enough, then to the second, then numbered.
 */
export function times(versions: Version[], now: Date, locale?: string, timeZone?: string): Map<string, string> {
  const short = versions.map(({ timestamp }) => when(timestamp, now, locale, timeZone));
  const exact = versions.map(({ timestamp }) => when(timestamp, now, locale, timeZone, true));
  const count = (list: string[], time: string) => list.filter((other) => other === time).length;
  return new Map(
    versions.map(({ name }, i) => {
      if (count(short, short[i]!) === 1) return [name, short[i]!];
      const number = count(exact, exact[i]!) > 1 ? ` (${count(exact.slice(i), exact[i]!)})` : "";
      return [name, exact[i]! + number];
    }),
  );
}

/** "At 16:48" for today, "On 22 Dec, 19:05" for a day before. time is how times() says it. */
export function at(time: string, iso: string, now: Date, locale?: string, timeZone?: string): string {
  // when() names the day only for another day than the one it is told is today.
  const today = when(iso, now, locale, timeZone) === when(iso, new Date(iso), locale, timeZone);
  return `${today ? "At" : "On"} ${time}`;
}

/** Why there is nothing to look back at. Saying only "none" would read like a fault. */
export function whyNone(canEdit: boolean): string {
  return canEdit
    ? "One is kept when someone saves it, or when whoever changes the page first checks that nobody else has changed it meanwhile. That hasn't happened here yet."
    : "Nobody has saved one. Copies kept before a change show only to people who can edit the page.";
}
