/** A canvas and who can open it. Its owner can share it from here. */
import { announce, el, paint } from "../shared/dom.ts";
import { startApp, type Host, type Outcome } from "../shared/host.ts";
import { ago, personName } from "../shared/words.ts";
import { linkFrom, parseCard, type Card, type Grant, type Kind, type Role } from "./data.ts";
import { access, addressFrom, everyoneIn, roleNote, targetInSentence, targetName } from "./words.ts";
import "./style.css";

const root = document.getElementById("root")!;
type Target = { kind: Kind; target: string };
type Step = { name: "home" } | { name: "who" } | { name: "role"; to: Target } | { name: "link"; address: string };

const CHOICES: [Role, string][] = [
  ["viewer", "View the page"],
  ["commenter", "View and comment"],
  ["editor", "View, comment and change it"],
];

class View {
  private step: Step = { name: "home" };
  private role: Role = "viewer";
  private readonly typed = { user: "", group: "" };
  private busy = "";
  private note = "";
  private problem = false;

  constructor(
    private card: Card,
    private readonly host: Host,
  ) {}

  draw(focus?: string): void {
    const { step } = this;
    if (step.name === "home") paint(root, this.home(), focus);
    else if (step.name === "who") paint(root, this.who(), focus);
    else if (step.name === "role") paint(root, this.roles(step.to), focus);
    else paint(root, this.link(step.address), focus);
    const list = root.querySelector<HTMLElement>(".people");
    if (list && list.scrollHeight > list.clientHeight) list.tabIndex = 0; // so the keyboard can scroll it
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
    const row = (name: string, detail: string | false, action: HTMLElement) => el("li", { class: "row" }, el("div", { class: "grow wrap" }, el("p", {}, name), detail && el("p", { class: "muted small" }, detail)), action);
    return [
      this.heading("Who should be able to open it?", { name: "home" }, "share"),
      this.status(),
      el(
        "ul",
        { class: "people", key: "people", "aria-label": "People and links" },
        ...grants.map((grant, i) => {
          const name = targetName(grant, people);
          const which = grant.kind === "link" && links.length > 1 ? `, link ${grant.linkId}` : "";
          return row(name + which, roleNote(grant), this.button(`remove ${i}`, "Remove", () => void this.remove(grant), "", `Remove access for ${name}${which}`));
        }),
        !grants.some((grant) => grant.kind === "everyone") && row("Everyone who signs in", false, this.button("everyone", "Share", () => this.choose({ kind: "everyone", target: "" }), "", "Share with everyone who signs in")),
        row(links.length ? "Another link" : "Anyone with the link", false, this.button("make", "Make link", () => void this.makeLink())),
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

  private roles(to: Target) {
    const name = targetInSentence(to, this.people);
    return [
      this.heading(`What can ${to.kind === "user" ? name : "they"} do?`, { name: "who" }, to.kind === "everyone" ? "everyone" : to.kind),
      // The address in full, as this is where a typo would share it with a stranger.
      el("p", { class: "muted small wrap" }, to.kind === "user" ? to.target : targetName(to, this.people)),
      el(
        "div",
        { class: "choices", role: "radiogroup", "aria-label": "Access" },
        ...CHOICES.map(([role, label]) => el("label", { class: "row" }, el("input", { type: "radio", name: "role", key: role, checked: this.role === role, disabled: Boolean(this.busy), onchange: () => (this.role = role) }), label)),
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

  private heading(title: string, back: Step, focus: string) {
    return el("div", { class: "row head" }, el("h1", { class: "grow wrap" }, title), this.button("back", "Back", () => this.go(back, focus), "plain"));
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
    // Not "can no longer open it": a group or another link may still let them in.
    this.say(`${grant.kind === "link" ? "That link no longer works." : `No longer shared with ${name}.`}${read ? "" : " Couldn't load the new list."}`);
    this.draw("back"); // Not the next Remove, or a second Enter would remove that too.
  }

  private async refresh(): Promise<boolean> {
    const outcome = await this.host.read("show_canvas", { id: this.card.id });
    const card = outcome.state === "done" ? parseCard(outcome.result) : null;
    if (card) this.card = card;
    return card !== null;
  }

  /** After a change that didn't work, show how things stand now, so nobody acts on an old picture. */
  private async failed(outcome: Exclude<Outcome, { state: "done" }>): Promise<void> {
    const read = await this.refresh();
    if (!this.canShare) this.step = { name: "home" };
    const [, status, detail] = /^hub responded (\d{3}): (.*)/s.exec(outcome.message) ?? [];
    if (outcome.state === "unknown") this.say(`No confirmation came back, so check before you try again.${read ? " This is how access stands now." : ""}`, true);
    else if (status === "403") this.say("You may not change who can open this page.", true);
    else this.say(`That didn't work: ${detail || outcome.message || "no reason given"}`, true);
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
    new View(card, host).draw();
  },
});
