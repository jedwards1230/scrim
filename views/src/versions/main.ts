/** Shows a canvas's earlier versions, what is different now, and brings one back. */
import { announce, el, paint } from "../shared/dom.ts";
import { startApp, textOf, type CallToolResult, type Host, type Outcome } from "../shared/host.ts";
import { isMissing, MISSING, when } from "../shared/words.ts";
import { parseVersions, type Version, type Versions } from "./data.ts";
import { changes, fitting, rows, type Row } from "./diff.ts";
import { at, EDITORS_ONLY, NONE_YET, reason, times } from "./words.ts";
import "./style.css";

const FIRST = 5;
const root = document.getElementById("root")!;

/** A file as it was or is: its text, "none" when it wasn't there, or why it can't be shown. */
type Content = { text: string } | "none" | { problem: string };

class View {
  private selected: string | undefined; // a version's name
  private side: "old" | "new" = "old";
  private all = false;
  private wholeOf = ""; // the comparison shown in full
  private chosen = false; // whether the person picked a version
  /** Whether the hub may have changed since this.data was read. */
  private stale = false;
  private times = new Map<string, string>();
  private gone = false;
  private reads = 0;
  private asking = false; // whether to restore the selected version
  private busy = "";
  private note = "";
  private problem = false;
  private undo: string | undefined; // the version that brings back what a restore replaced
  private readonly contents = new Map<string, Content | Promise<Content>>();

  constructor(
    private readonly host: Host,
    private data: Versions,
  ) {
    this.selected = data.versions[0]?.name;
  }

  draw(focus?: string): void {
    if (this.gone) return paint(root, [el("p", {}, MISSING)]);
    if (!this.data.canEdit) return paint(root, [el("p", {}, EDITORS_ONLY), this.age(), this.status()], focus);
    const version = this.version;
    this.times = times(this.data.versions, new Date(), this.host.locale, this.host.timeZone);
    if (!version) return paint(root, [el("p", { class: "wrap" }, `No earlier versions of ${this.data.title}.`), el("p", { class: "muted small" }, NONE_YET), this.age(), this.status()], focus);
    paint(root, [this.age(), el("div", { class: "two" }, el("div", {}, this.comparison(version), this.toggle(version)), el("div", {}, this.list(), this.actions(version))), this.status()], focus);
    const pane = root.querySelector<HTMLElement>(".pane");
    if (pane && pane.scrollHeight > pane.clientHeight) pane.tabIndex = 0; // so the keyboard can scroll it
    void this.load(version);
  }

  /** A chat opened again shows the old answer, so read it anew. Nothing is announced unless it matters. */
  async freshen(): Promise<void> {
    const before = this.data.version;
    if (this.host.canCall) await this.refresh();
    else this.stale = true;
    if (this.busy && !this.gone) return;
    if (this.asking) {
      if (this.data.version === before && !this.gone) return;
      this.asking = false;
      this.say("The page has changed, so look at it again before you restore a version.", true);
    }
    this.draw();
  }

  private async checkAgain(): Promise<void> {
    this.start("Checking…");
    const read = await this.refresh();
    this.say(read ? "" : "Still couldn't check.", true);
    this.draw(read ? this.selected : "again");
  }

  /** Dates what is shown once it may be out of date. */
  private age(): HTMLElement | false {
    if (!this.stale || this.busy) return false;
    const { host } = this;
    const time = when(this.data.asOf, new Date(), host.locale, host.timeZone);
    return el(
      "div",
      { class: "row" },
      el("p", { class: "muted small" }, time ? `As of ${time}.` : "This may be out of date."),
      host.canCall && el("button", { type: "button", class: "plain", key: "again", onclick: () => void this.checkAgain() }, "Check again"),
    );
  }

  private get version(): Version | undefined {
    return this.data.versions.find(({ name }) => name === this.selected);
  }

  /** The file that changed, or the canvas's main one when a version is not about a single file. */
  private fileOf(version: Version): string {
    return version.change?.path || this.data.file;
  }

  private time(version: Version): string {
    return this.times.get(version.name) ?? "";
  }

  private at(version: Version): string {
    return at(this.time(version), version.timestamp, new Date(), this.host.locale, this.host.timeZone);
  }

  private key(version: Version | null, file: string): string {
    return JSON.stringify([version?.name ?? null, version ? "" : this.data.version, file]);
  }

  private comparison(version: Version): HTMLElement {
    const file = this.fileOf(version);
    const [old, now] = [this.contents.get(this.key(version, file)), this.contents.get(this.key(null, file))];
    const pane = (title: string, ...shown: (HTMLElement | false)[]) =>
      el("div", { class: "pane", key: `pane ${version.name} ${this.side}`, role: "group", "aria-label": this.side === "old" ? this.at(version) : "Now" }, el("p", { class: "small wrap" }, title), ...shown);

    if (!file) return pane("This page has no files now, so there is nothing to compare.");
    if (!this.host.canCall) return pane("This chat app can't load the versions to compare them.");
    if (!old || !now || old instanceof Promise || now instanceof Promise) return pane(`Comparing ${file}…`);
    if (typeof old === "object" && "problem" in old) return pane(old.problem);
    if (typeof now === "object" && "problem" in now) return pane(now.problem);
    if (old === "none" && now === "none") return pane(`${file} is in neither version.`, this.others());
    if (old === "none") return pane(this.side === "old" ? `${file} wasn't there yet.` : `${file} was added since.`, this.others());
    if (now === "none") return pane(this.side === "old" ? `${file} was there, and is gone now.` : `${file} isn't there any more.`, this.others());

    const [a, b] = [old.text.split("\n"), now.text.split("\n")];
    const found = changes(a, b);
    if (found.length === 0) return pane(`${file} is the same now.`, this.others());
    const title = found.length === 1 ? `1 place in ${file} is different now.` : `${found.length} places in ${file} are different now.`;
    const lines = rows(this.side, a, b, found);
    const which = this.key(version, `${this.side} ${file}`);
    const whole = this.wholeOf === which;
    const cut = whole ? 0 : lines.length - fitting(lines);
    const shown = pane(
      title,
      this.others(),
      el("div", { class: "code" }, ...lines.slice(0, lines.length - cut).map((row) => this.row(row))),
      cut > 0 && el("button", { type: "button", class: "plain", key: "lines", onclick: () => {
        this.wholeOf = which;
        this.draw(`pane ${version.name} ${this.side}`);
      } }, `Show ${cut} more ${cut === 1 ? "line" : "lines"}`),
    );
    if (whole) shown.classList.add("whole");
    return shown;
  }

  private row(row: Row): HTMLElement {
    if (row.kind === "gap") return el("p", { class: "muted", "aria-hidden": "true" }, "⋯");
    if (row.kind === "missing") return el("p", { class: "missing" }, `${row.count === 1 ? "1 line" : `${row.count} lines`} ${this.side === "old" ? "added here since" : "removed here"}`);
    return el(row.kind === "same" ? "p" : this.side === "old" ? "del" : "ins", { class: "wrap" }, row.text || " ");
  }

  /** A restore brings back every file, and only one of them is compared. */
  private others(): HTMLElement | false {
    return this.data.fileCount > 1 && el("p", { class: "muted small" }, `This page has ${this.data.fileCount} files. Only this one is compared.`);
  }

  private toggle(version: Version): HTMLElement {
    const button = (side: "old" | "new", label: string) => el("button", { type: "button", key: side, "aria-pressed": String(this.side === side), onclick: () => this.show(side) }, label);
    return el("div", { class: "toggle", role: "group", "aria-label": "Compare" }, button("old", this.at(version)), button("new", "Now"));
  }

  private show(side: "old" | "new"): void {
    this.side = side;
    this.chosen = true;
    this.draw();
  }

  private list(): HTMLElement {
    const { versions, total } = this.data;
    const everyone = versions.flatMap(({ change }) => (change ? [change.author] : []));
    const shown = this.all ? versions : versions.slice(0, FIRST);
    const more = versions.length - shown.length;
    return el(
      "div",
      { class: "versions", key: "versions", role: "group", "aria-label": "Versions" },
      ...shown.map((version) =>
        el(
          "button",
          { type: "button", class: "version", key: version.name, "aria-pressed": String(version.name === this.selected), disabled: Boolean(this.busy), onclick: () => this.select(version) },
          el("b", {}, this.time(version)),
          el("span", { class: "small wrap grow" }, reason(version, everyone)),
        ),
      ),
      more > 0 && el("button", { type: "button", class: "plain", key: "more", onclick: () => this.showAll(shown.length) }, `Show ${more} more`),
      this.all && total > versions.length && el("p", { class: "muted small" }, `The newest ${versions.length} of ${total} versions.`),
    );
  }

  private select(version: Version): void {
    this.selected = version.name;
    this.chosen = true;
    this.side = "old";
    this.asking = false;
    if (!this.undo) this.say("");
    this.draw();
  }

  private showAll(from: number): void {
    this.all = true;
    this.draw(this.data.versions[from]?.name);
  }

  private actions(version: Version): HTMLElement | false {
    if (!this.host.canCall) return false;
    if (!this.data.canRestore) return el("p", { class: "muted small after" }, "You can look at earlier versions of this page, but not restore them.");
    const time = this.time(version);
    const button = (key: string, label: string, kind: string, onclick: () => void) => el("button", { type: "button", class: kind, key, disabled: Boolean(this.busy), onclick }, label);
    if (!this.asking) return el("div", { class: "row after" }, button("restore", `Restore ${time}`, "primary", () => this.ask(true)));
    return el(
      "div",
      { class: "after", role: "group", "aria-label": "Confirm" },
      el("p", {}, `Replace the page and all its files, for everyone who can open it, with what was there ${this.at(version).replace(/^./, (first) => first.toLowerCase())}? What is there now is saved first.`),
      // The way out comes first in line for a second Enter.
      el("div", { class: "row after" }, button("yes", "Replace the page", "primary", () => void this.restore(version)), button("no", "Cancel", "", () => this.ask(false))),
    );
  }

  private ask(asking: boolean): void {
    this.asking = asking;
    this.chosen = true;
    this.undo = undefined;
    this.say("");
    this.draw(asking ? "no" : "restore");
  }

  private status(): HTMLElement | false {
    const text = this.busy || this.note;
    if (!text) return false;
    const undo = this.undo && !this.busy && el("button", { type: "button", class: "plain", key: "undo", onclick: () => void this.putBack() }, "Undo");
    return el("div", { class: "row status" }, el("p", { class: `small grow wrap ${this.busy ? "muted" : this.problem ? "warn" : "ok"}` }, text), undo);
  }

  private say(note: string, problem = false): void {
    this.busy = "";
    this.note = note;
    this.problem = problem;
    if (note) announce(note);
  }

  private start(busy: string): void {
    this.say("");
    this.asking = false;
    this.undo = undefined;
    this.busy = busy;
    announce(busy);
    this.draw();
  }

  private async restore(version: Version): Promise<void> {
    if (this.busy) return;
    const time = this.time(version);
    const replaced = this.data.version;
    this.start(`Restoring ${time}…`);
    const outcome = await this.revert(version.name);
    if (outcome.state !== "done") return this.failed(outcome);
    const read = await this.refresh();
    // What was replaced is the copy whose base is the version this named. No
    // Undo if somebody changed the page after that: it would undo theirs too.
    this.undo = read ? this.data.versions.find(({ change }) => change?.operation === "revert" && change.base === replaced && change.result === this.data.version)?.name : undefined;
    this.side = "new";
    this.say(`Restored the page from ${time}. The one it replaced is saved too.`);
    this.draw(this.undo ? "undo" : "restore");
  }

  private async putBack(): Promise<void> {
    const name = this.undo;
    if (!name || this.busy) return;
    this.start("Putting it back…");
    const outcome = await this.revert(name);
    if (outcome.state !== "done") return this.failed(outcome);
    await this.refresh();
    this.say("Put back the page you had.");
    this.draw("restore");
  }

  // Naming the version on screen makes the hub refuse when the page has changed
  // since, and keep a copy of what it replaces.
  private revert(name: string): Promise<Outcome> {
    return this.host.write("revert", { id: this.data.id, snapshot: name, expected_version: this.data.version });
  }

  /** Reads the versions again and stays on the selected one, if it is still there. */
  private async refresh(): Promise<boolean> {
    const turn = ++this.reads;
    const outcome = await this.host.read("show_versions", { id: this.data.id });
    if (turn !== this.reads) return false; // A later read, after a change, knows better.
    const data = outcome.state === "done" ? parseVersions(outcome.result) : null;
    this.stale = !data;
    this.gone = outcome.state === "refused" && isMissing(outcome.message);
    if (!data) return false;
    this.data = data;
    if (!data.canEdit) this.asking = false;
    if (!this.version || !this.chosen) this.selected = data.versions[0]?.name;
    return true;
  }

  /** After a change that didn't work, show how things stand now. */
  private async failed(outcome: Exclude<Outcome, { state: "done" }>): Promise<void> {
    const before = this.data.version;
    const read = await this.refresh();
    const now = read ? " This is how things stand now." : "";
    const status = /^(?:hub responded |canvas (?:version )?conflict \()(\d{3})/.exec(outcome.message)?.[1];
    if (outcome.state === "unknown") {
      const how = !read ? "" : this.data.version === before ? " The page hasn't changed." : " The page has changed: look at it before you try again.";
      this.say(`No confirmation came back.${how || " Check the page before you try again."}`, true);
    } else if (status === "409") this.say(`The page changed in the meantime, so nothing was restored.${now}`, true);
    else if (status === "403") this.say("You may not restore this page.", true);
    else if (status === "404") this.say(`That version is gone.${now}`, true);
    else this.say(`That didn't work.${now}`, true);
    this.draw();
  }

  /** Reads both sides of the comparison, one after the other: the server runs one file call per person at a time. */
  private async load(version: Version): Promise<void> {
    const file = this.fileOf(version);
    if (!file || !this.host.canCall || this.busy) return;
    let loaded = false;
    for (const from of [version, null]) {
      const key = this.key(from, file);
      if (this.contents.has(key)) {
        await this.contents.get(key);
        continue;
      }
      const reading = this.queue(() => this.readFile(from, file));
      this.contents.set(key, reading);
      this.contents.set(key, await reading);
      loaded = true;
    }
    if (loaded) this.draw();
  }

  private last: Promise<unknown> = Promise.resolve();
  private queue<T>(work: () => Promise<T>): Promise<T> {
    const done = this.last.then(work);
    this.last = done.catch(() => undefined);
    return done;
  }

  private async readFile(from: Version | null, file: string): Promise<Content> {
    const outcome = await this.host.read("read_file", { id: this.data.id, path: file, ...(from && { snapshot: from.name }) });
    if (outcome.state === "done") return { text: textOf(outcome.result) };
    if (/^hub responded 404: file not found/.test(outcome.message)) return "none";
    if (/not UTF-8 text/.test(outcome.message)) return { problem: `${file} isn't text, so it can't be compared here.` };
    if (/^hub responded 413|exceeds the .* limit/.test(outcome.message)) return { problem: `${file} is too large to compare here.` };
    if (/^hub responded 404: no such snapshot/.test(outcome.message)) return { problem: "This version is gone, or you can't edit this page any more." };
    return { problem: `Couldn't load ${file} to compare it.` };
  }
}

startApp({
  name: "scrim versions",
  root,
  subject: "the versions",
  show(result: CallToolResult, _args, host) {
    const data = parseVersions(result);
    if (!data) throw new Error("not a versions result");
    const view = new View(host, data);
    view.draw();
    void view.freshen();
  },
});
