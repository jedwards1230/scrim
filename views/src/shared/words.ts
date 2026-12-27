/** How people and times are put into words. No DOM, so words.test.ts covers it. */
function splitEmail(author: string): [string, string] | null {
  const at = author.lastIndexOf("@");
  return at > 0 && at < author.length - 1 && !/\s/.test(author) ? [author.slice(0, at), author.slice(at + 1)] : null;
}

/**
 * The hub names a person by email address and gives no display name. Show the
 * part before the @, as written, and add the domain only when two of the people
 * shown would otherwise look the same.
 */
export function personName(author: string, everyone: string[]): string {
  const email = splitEmail(author);
  if (!email) return author || "Someone";
  const [name, domain] = email;
  const clash = everyone.some((other) => {
    const split = splitEmail(other);
    return split && split[0].toLowerCase() === name.toLowerCase() && split[1].toLowerCase() !== domain.toLowerCase();
  });
  return clash ? `${name} (${domain})` : name;
}

/** The hub's "not found" also covers what this person may not see, so claim neither. */
export const MISSING = "This page doesn't exist, or you can't open it.";
export const isMissing = (message: string): boolean => /^(canvas not found|hub responded 404|canvas: invalid id)/.test(message);

/** What a person reads when scrim refused to show something. Its own words are for the agent. */
export const whyNot = (message: string, subject: string): string => (isMissing(message) ? MISSING : `Couldn't load ${subject}.`);

const TIME: Intl.DateTimeFormatOptions = { hour: "numeric", minute: "2-digit" };
const DAY: Intl.DateTimeFormatOptions = { year: "numeric", month: "numeric", day: "numeric" };

function format(at: Date, options: Intl.DateTimeFormatOptions, locale?: string, timeZone?: string): string {
  try {
    return new Intl.DateTimeFormat(locale, { ...options, timeZone }).format(at);
  } catch {
    return new Intl.DateTimeFormat(undefined, options).format(at); // The host sent an unknown locale or zone.
  }
}

/**
 * A point in time: "16:02" today, "22 Dec, 19:05" this year, "26 Dec 2025"
 * before that. exact adds what sets two apart: the seconds, and always the time.
 */
export function when(iso: string, now: Date, locale?: string, timeZone?: string, exact = false): string {
  const time: Intl.DateTimeFormatOptions = exact ? { ...TIME, second: "2-digit" } : TIME;
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return "";
  const same = (options: Intl.DateTimeFormatOptions) => format(date, options, locale, timeZone) === format(now, options, locale, timeZone);
  if (same(DAY)) return format(date, time, locale, timeZone);
  if (same({ year: "numeric" })) return format(date, { month: "short", day: "numeric", ...time }, locale, timeZone);
  return format(date, { year: "numeric", month: "short", day: "numeric", ...(exact && time) }, locale, timeZone);
}

/** How long ago something was, for a sentence: "just now", "5 min ago", "today, 16:02", "yesterday", "22 Dec". */
export function ago(iso: string, now: Date, locale?: string, timeZone?: string): string {
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return "";
  const minutes = (now.getTime() - date.getTime()) / 60_000;
  if (Math.abs(minutes) < 1) return "just now";
  if (minutes > 0 && minutes < 60) return `${Math.floor(minutes)} min ago`;
  const day = (at: Date) => format(at, DAY, "en-GB", timeZone);
  if (day(date) === day(now)) return `today, ${format(date, TIME, locale, timeZone)}`;
  // Noon to noon, so a day of 23 or 25 hours can't skip one.
  const [d, m, y] = day(now).split("/").map(Number) as [number, number, number];
  const before = new Date(Date.UTC(y, m - 1, d - 1, 12));
  if (day(date) === format(before, DAY, "en-GB", "UTC")) return "yesterday";
  const sameYear = day(date).slice(-4) === day(now).slice(-4);
  return format(date, sameYear ? { month: "short", day: "numeric" } : { year: "numeric", month: "short", day: "numeric" }, locale, timeZone);
}
