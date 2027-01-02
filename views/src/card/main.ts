/** A canvas and who can open it. Its owner can share it from here. */
import { announce, el, paint } from "../shared/dom.ts";
import { startApp, type Host, type Outcome } from "../shared/host.ts";
import { ago, isMissing, MISSING, when } from "../shared/words.ts";
import { linkFrom, parseCard, type Card, type Grant, type Kind, type Role } from "./data.ts";
import { access, addressFrom, everyoneIn, roleNote, targetInSentence, targetName } from "./words.ts";
import "./style.css";

const root = document.getElementById("root")!;
type Target = { kind: Kind; target: string };
type Step = { name: "home" } | { name: "who" } | { name: "role"; to: Target } | { name: "unlink"; grant: Grant } | { name: "link"; address: string };

const CHOICES: [Role, string][] = [
  ["viewer", "View the page"],
  ["commenter", "View and comment"],
  ["contributor", "View, comment and contribute shared data and uploads"],
  ["editor", "View, comment and change it"],
];

const BACK = "‹ Back to access";
/** People and groups listed before "Show N more". Everyone and links always show. */
const FIRST = 4;

class View {
  private step: Step = { name: "home" };
  private role: Role = "viewer";
  private readonly typed = { user: "", group: "" };
  private busy = "";
  private note = "";
  private problem = false;
  private all = false;
  /** Whether the hub may have changed since this.card was read. */
  private stale = false;
  private gone = false;
  private reads = 0;

  constructor(
    private card: Card,
    private readonly host: Host,
  ) {}

  draw(focus?: string): void {
    if (this.gone) return paint(root, [el("p", {}, MISSING)]);
    const { step } = this;
    if (step.name === "home") paint(root, this.home(), focus);
    else if (step.name === "who") paint(root, this.who(), focus);
    else if (step.name === "role") paint(root, this.roles(step.to), focus);
    else if (step.name === "unlink") paint(root, this.unlink(step.grant), focus);
    else paint(root, this.link(step.address), focus);
    const list = root.querySelector<HTMLElement>(".people");
    if (list && list.scrollHeight > list.clientHeight) list.tabIndex = 0; // so the keyboard can scroll it
  }

  /**
   * A chat opened again shows the old answer, so read it anew. Quietly: nothing
   * is announced, and a step someone is already in stays as it is.
   */
  async freshen(): Promise<void> {
    if (this.host.canCall) await this.refresh();
    else this.stale = true;
    if (this.gone || (this.step.name === "home" && !this.busy)) this.draw();
  }

  private async checkAgain(): Promise<void> {
    this.start("Checking…");
    const read = await this.refresh();
    this.say(read ? "" : "Still couldn't check.", true);
    this.draw(!read ? "again" : this.step.name === "home" ? "open" : "back");
  }

  private home() {
    const { card, host } = this;
    const updated = ago(card.modifiedAt, new Date(), host.locale, host.timeZone);
    return [
      el(
        "div",
        { class: "card" },
        card.icon && el("div", { class: "icon", "aria-hidden": "true" }, card.icon),
        el(
          "div",
          { class: "grow" },
          el("h1", { class: "wrap" }, card.title),
          updated && el("p", { class: "muted small" }, `Updated ${updated}`),
          card.description && el("p", { class: "about wrap" }, card.description),
          el("p", { class: "access wrap" }, access(card)),
          this.age(),
          this.status(),
          el(
            "div",
            { class: "row actions" },
            card.url && host.canOpen && this.button("open", "Open page", () => void this.open(), "primary"),
            this.canShare && this.button("share", card.grants?.length ? "Change access" : "Share", () => this.go({ name: "who" }, "back")),
          ),
          // Without this the page could not be reached from here at all.
          card.url && !host.canOpen && el("p", { class: "muted small wrap" }, card.url),
        ),
      ),
    ];
  }

  // Grants decide nothing on a hub without sign-in, so sharing would only pretend.
  private get canShare(): boolean {
    return this.card.canShare && this.card.enforced && this.host.canCall;
  }

  private who() {
    const { grants, people } = this;
    const links = grants.filter((grant) => grant.kind === "link");
    const named = grants.filter((grant) => grant.kind === "user" || grant.kind === "group");
    const cut = this.all || named.length <= FIRST + 1 ? [] : named.slice(FIRST);
    const row = (name: string, detail: string | false, action: HTMLElement) => el("li", { class: "row" }, el("div", { class: "grow wrap" }, el("p", {}, name), detail && el("p", { class: "muted small" }, detail)), action);
    return [
      this.heading("Who should be able to open it?", "‹ Back to page", { name: "home" }, "share"),
      this.age(),
      this.status(),
      el(
        "ul",
        { class: "people", key: "people", "aria-label": "People and links" },
        ...grants.filter((grant) => !cut.includes(grant)).map((grant, i) => {
          const which = grant.kind === "link" && links.length > 1 ? `, link ${links.indexOf(grant) + 1}` : "";
          const name = targetName(grant, people) + which;
          const remove = () => (grant.kind === "link" ? this.go({ name: "unlink", grant }, "keep") : void this.remove(grant));
          return row(name, roleNote(grant), this.button(`remove ${i}`, "Remove", remove, "", `Remove access for ${name}`));
        }),
        cut.length > 0 && el("li", { class: "row" }, this.button("more", `Show ${cut.length} more`, () => {
          this.all = true;
          this.draw(`remove ${FIRST}`);
        }, "plain")),
        !grants.some((grant) => grant.kind === "everyone") && row("Everyone who signs in", false, this.button("everyone", "Share", () => this.choose({ kind: "everyone", target: "" }), "", "Share with everyone who signs in")),
        row(links.length ? "Another link" : "Anyone with the link", "Whoever gets the link can view the page, without signing in", this.button("make", "Make link", () => void this.makeLink())),
      ),
      this.typeIn("user", "A person's email address", () => {
        const address = addressFrom(this.typed.user);
        if (address) this.choose({ kind: "user", target: address });
        else this.complain("Enter the whole email address the person signs in with.", "user");
      }),
      this.typeIn("group", "A group's exact name", () => {
        const group = this.typed.group.trim();
        if (group) this.choose({ kind: "group", target: group });
        else this.complain("Enter the name of the group first.", "group");
      }),
    ];
  }

  private typeIn(kind: "user" | "group", label: string, share: () => void) {
    const input = el("input", {
      type: "text",
      inputmode: kind === "user" && "email",
      key: kind,
      "aria-label": label,
      placeholder: label,
      autocomplete: "off",
      autocapitalize: "none",
      spellcheck: "false",
      readonly: Boolean(this.busy),
      oninput: () => (this.typed[kind] = input.value),
      onkeydown: (event) => {
        const { key, isComposing } = event as KeyboardEvent;
        if (key === "Enter" && !isComposing && !this.busy) share();
      },
    });
    input.value = this.typed[kind];
    return el("div", { class: "row type" }, input, this.button(`share ${kind}`, "Share", share, "", kind === "user" ? "Share with this person" : "Share with this group"));
  }

  private unlink(grant: Grant) {
    return [
      this.heading("Stop this link from working?", BACK, { name: "who" }, "make"),
      el("p", { class: "about" }, "After this, whoever has only this link can't open the page. It can't be turned back on, but you can make a new link."),
      el("div", { class: "row actions" }, this.button("do", "Remove link", () => void this.remove(grant), "primary"), this.button("keep", "Keep it", () => this.go({ name: "who" }, "make"))),
      this.status(),
    ];
  }

  private roles(to: Target) {
    const name = targetInSentence(to, this.people);
    return [
      this.heading(`What can ${to.kind === "user" ? name : "they"} do?`, BACK, { name: "who" }, to.kind === "everyone" ? "everyone" : to.kind),
      // The address in full, as this is where a typo would share it with a stranger.
      el("p", { class: "muted small wrap" }, to.kind === "user" ? to.target : targetName(to, this.people)),
      el(
        "div",
        { class: "choices", role: "radiogroup", "aria-label": "Access" },
        ...CHOICES.filter(([role]) => role !== "contributor" || to.kind === "user" || to.kind === "group").map(([role, label]) => el("label", { class: "row" }, el("input", { type: "radio", name: "role", key: role, checked: this.role === role, disabled: Boolean(this.busy), onchange: () => (this.role = role) }), label)),
      ),
      this.status(),
      el("div", { class: "row actions" }, this.button("do", `Share with ${name}`, () => void this.share(to), "primary")),
    ];
  }

  private link(address: string) {
    const input = el("input", { type: "text", key: "address", readonly: true, "aria-label": "Share link", onfocus: () => input.select() });
    input.value = address;
    return [
      el("h1", {}, "Anyone with this link can view the page"),
      el(
        "div",
        { class: "secret" },
        el("p", {}, el("strong", {}, "Save this link now. "), "Scrim shows it only once and can't look it up again."),
        el(
          "div",
          { class: "row" },
          input,
          this.button("select", "Select", () => {
            this.say("Link selected, ready to copy.");
            this.draw("address");
            root.querySelector<HTMLInputElement>("[data-key=address]")?.select();
          }),
          this.button("saved", "I saved it", () => {
            this.go({ name: "home" }, "open", "The link still works. To replace it, make a new one and remove this one.");
          }),
        ),
      ),
      this.status(),
    ];
  }

  private button(key: string, label: string, onclick: () => void, kind = "", name?: string): HTMLButtonElement {
    return el("button", { type: "button", class: kind, key, disabled: Boolean(this.busy), "aria-label": name, onclick }, label);
  }

  private heading(title: string, label: string, back: Step, focus: string) {
    return el("div", { class: "head" }, this.button("back", label, () => this.go(back, focus), "plain"), el("h1", { class: "wrap" }, title));
  }

  /** Dates what is shown once it may be out of date. */
  private age(): HTMLElement | false {
    if (!this.stale || this.busy) return false;
    const { host } = this;
    const at = when(this.card.asOf, new Date(), host.locale, host.timeZone);
    return el(
      "div",
      { class: "row age" },
      el("p", { class: "muted small" }, at ? `As of ${at}.` : "This may be out of date."),
      host.canCall && this.button("again", "Check again", () => void this.checkAgain(), "plain"),
    );
  }

  private status(): HTMLElement | false {
    const text = this.busy || this.note;
    return Boolean(text) && el("p", { class: `small wrap status ${this.busy ? "muted" : this.problem ? "warn" : "ok"}` }, text);
  }

  private get people(): string[] {
    return everyoneIn(this.card);
  }

  private get grants(): Grant[] {
    const order: Kind[] = ["user", "group", "everyone", "link"];
    return [...(this.card.grants ?? [])].sort((a, b) => order.indexOf(a.kind) - order.indexOf(b.kind));
  }

  private say(note: string, problem = false): void {
    this.busy = "";
    this.note = note;
    this.problem = problem;
    if (note) announce(note);
  }

  private complain(note: string, focus: string): void {
    this.say(note, true);
    this.draw(focus);
  }

  private start(busy: string): void {
    this.say("");
    this.busy = busy;
    announce(busy);
    this.draw();
  }

  private go(step: Step, focus: string, note = ""): void {
    if (step.name === "home") this.all = false;
    this.step = step;
    this.say(note);
    this.draw(focus);
  }

  private find(to: Target): Grant | undefined {
    const same = (a: string, b: string) => (to.kind === "user" ? a.toLowerCase() === b.toLowerCase() : a === b);
    return this.card.grants?.find((grant) => grant.kind === to.kind && same(grant.target, to.target));
  }

  private choose(to: Target): void {
    this.role = this.find(to)?.role ?? "viewer";
    this.go({ name: "role", to }, this.role);
  }

  private async open(): Promise<void> {
    const opened = await this.host.open(this.card.url);
    this.say(opened ? "" : `The chat app didn't open the page. Its address is ${this.card.url}`, true);
    this.draw();
  }

  private async share(to: Target): Promise<void> {
    this.start("Sharing…");
    const outcome = await this.host.write("share_canvas", { id: this.card.id, target_kind: to.kind, ...(to.target && { target: to.target }), role: this.role });
    if (outcome.state !== "done") return this.failed(outcome);
    if (to.kind === "user" || to.kind === "group") this.typed[to.kind] = "";
    const read = await this.refresh();
    const grant = this.find(to);
    const name = targetInSentence(to, this.people);
    this.go({ name: "home" }, "share", !read ? `Shared with ${name}. Couldn't load the new list.` : grant?.pending ? `Shared with ${name}, who can open it after signing in as ${grant.target}.` : `Shared with ${name}.`);
  }

  private async makeLink(): Promise<void> {
    this.start("Making a link…");
    const outcome = await this.host.write("share_canvas", { id: this.card.id, target_kind: "link" });
    if (outcome.state !== "done") return this.failed(outcome);
    // Shown here and nowhere else: not announced, logged or handed to the chat.
    const address = linkFrom(outcome.result, this.card.url);
    await this.refresh();
    if (address) return this.go({ name: "link", address }, "address");
    this.say("The link was made, but it didn't arrive here. Remove it and make another.", true);
    this.draw();
  }

  private async remove(grant: Grant): Promise<void> {
    const name = targetInSentence(grant, this.people);
    this.start("Removing…");
    const outcome = await this.host.write("unshare_canvas", { id: this.card.id, target_kind: grant.kind, grant: grant.kind === "link" ? grant.linkId : grant.kind === "everyone" ? "everyone" : grant.target });
    if (outcome.state !== "done") return this.failed(outcome);
    const read = await this.refresh();
    this.step = { name: "who" };
    // Not "can no longer open it": a group or another link may still let them in.
    this.say(`${grant.kind === "link" ? "That link no longer works." : `No longer shared with ${name}.`}${read ? "" : " Couldn't load the new list."}`);
    this.draw("back"); // Not the next Remove, or a second Enter would remove that too.
  }

  private async refresh(): Promise<boolean> {
    const turn = ++this.reads;
    const outcome = await this.host.read("show_canvas", { id: this.card.id });
    if (turn !== this.reads) return false; // A later read, after a change, knows better.
    const card = outcome.state === "done" ? parseCard(outcome.result) : null;
    if (card) this.card = card;
    this.stale = !card;
    this.gone = outcome.state === "refused" && isMissing(outcome.message);
    return card !== null;
  }

  /** After a change that didn't work, show how things stand now, so nobody acts on an old picture. */
  private async failed(outcome: Exclude<Outcome, { state: "done" }>): Promise<void> {
    const read = await this.refresh();
    if (!this.canShare) this.step = { name: "home" };
    const [, status] = /^hub responded (\d{3})/.exec(outcome.message) ?? [];
    const now = read ? " This is how access stands now." : "";
    if (outcome.state === "unknown") this.say(`No confirmation came back, so check before you try again.${now}`, true);
    else if (status === "403") this.say("You may not change who can open this page.", true);
    else if (status === "400") this.say("That address or name wasn't accepted.", true);
    else this.say(`That didn't work.${now}`, true);
    this.draw();
  }
}

startApp({
  name: "scrim card",
  root,
  subject: "the page",
  show(result, _args, host) {
    const card = parseCard(result);
    if (!card) throw new Error("not a show_canvas result");
    const view = new View(card, host);
    view.draw();
    void view.freshen();
  },
});
