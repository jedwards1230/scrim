/** Goes through a canvas's open comments one at a time: reply, resolve, or pass one to the chat. */
import { announce, el, paint } from "../shared/dom.ts";
import { startApp, type CallToolResult, type Host, type Outcome } from "../shared/host.ts";
import { parseComments, type Comments, type Thread } from "./data.ts";
import { Quotes } from "./source.ts";
import { isMissing, MISSING, personName, when } from "../shared/words.ts";
import { byline, chatText, pageOf, placeOf } from "./words.ts";
import "./style.css";

const MAX_REPLY_BYTES = 8 << 10;
const root = document.getElementById("root")!;

interface Reply {
  body: string;
  suggestedLabel: string;
}

class View {
  private data: Comments;
  private current = 0;
  private busy = "";
  private note = "";
  private problem = false;
  private opening = true; // until the comments have been read again
  /** Whether the hub may have changed since this.data was read. */
  private old = false;
  private gone = false;
  private reads = 0;
  private reading: Promise<unknown> = Promise.resolve();
  private resolved: string | null = null; // the thread Undo reopens
  private readonly replies = new Map<string, Reply>(); // unsent drafts by thread; an entry means the box is open
  private readonly quotes = new Map<string, string>();
  private readonly chosen = new Map<string, string>(); // texts handed to the chat, by thread
  private readonly source: Quotes;

  constructor(
    private readonly canvas: string,
    private readonly host: Host,
    data: Comments,
  ) {
    this.data = { ...data, threads: data.threads.filter((thread) => !thread.resolved) };
    this.source = new Quotes(host, canvas);
  }

  /**
   * A chat opened again shows the old answer, so read it anew. Quietly: nothing
   * is announced, and nothing moves under someone who is writing a reply.
   */
  async freshen(): Promise<void> {
    if (this.host.canCall && this.canvas) await this.refresh(undefined, () => this.replies.size === 0);
    else this.old = true;
    this.opening = false;
    if (!this.busy || this.gone) this.draw();
  }

  private async checkAgain(): Promise<void> {
    this.start("Checking…");
    const read = await this.refresh(this.data.threads[this.current]?.id);
    this.say(read ? "" : "Still couldn't check.", true);
    this.draw(read ? "resolve" : "again");
  }

  /** Dates what is shown once it may be out of date. */
  private age(): HTMLElement | false {
    if (!this.old || this.busy) return false;
    const time = when(this.data.asOf, new Date(), this.host.locale, this.host.timeZone);
    return el(
      "div",
      { class: "row" },
      el("p", { class: "muted small" }, time ? `As of ${time}.` : "This may be out of date."),
      this.host.canCall && Boolean(this.canvas) && el("button", { type: "button", class: "plain", key: "again", onclick: () => void this.checkAgain() }, "Check again"),
    );
  }

  draw(focus?: string): void {
    if (this.gone) return paint(root, [el("p", {}, MISSING)]);
    const { threads } = this.data;
    const thread = threads[this.current];
    if (!thread) {
      const others = this.canvas ? ` on ${this.canvas}` : "";
      return paint(root, [el("p", { class: "wrap" }, `No open comments${others}.`), this.age(), this.status()], focus);
    }
    const reply = this.replies.get(thread.id);
    const count = threads.length === 1 ? "1 open comment" : `Comment ${this.current + 1} of ${threads.length} open`;
    const step = (by: number, key: string) => el("button", { type: "button", class: "plain", key, disabled: Boolean(this.busy), onclick: () => this.go(by) }, by < 0 ? "Previous" : "Next");
    paint(
      root,
      [
        el("div", { class: "row head" }, el("p", { class: "muted small grow" }, count), threads.length > 1 && step(-1, "previous"), threads.length > 1 && step(1, "next")),
        el("div", { class: "two" }, this.place(thread), el("div", { class: "side" }, this.messages(thread), this.stale(thread), reply ? this.replyBox(thread, reply) : this.actions(thread))),
        this.age(),
        this.status(),
      ],
      focus,
    );
    const messages = root.querySelector<HTMLElement>(".messages");
    if (messages && messages.scrollHeight > messages.clientHeight) messages.tabIndex = 0; // so the keyboard can scroll it
    void this.findQuote(thread);
  }

  private get everyone(): string[] {
    return this.data.threads.flatMap((thread) => thread.messages.map((message) => message.author));
  }

  // An anchor holds only for the version the thread was started on.
  private isStale(thread: Thread): boolean {
    return thread.messages[0]!.version !== this.data.version;
  }

  private place(thread: Thread): HTMLElement {
    const quote = this.quotes.get(thread.id);
    const page = pageOf(thread.anchor);
    return el("div", { class: "place" }, el("p", { class: "muted small" }, `About ${placeOf(thread.anchor)}`), quote && el("p", { class: "quote wrap" }, quote), page && el("p", { class: "muted small wrap" }, page));
  }

  private messages(thread: Thread): HTMLElement {
    const now = new Date();
    return el(
      "div",
      { class: "messages", key: `messages ${thread.id}`, role: "group", "aria-label": "Messages" },
      ...thread.messages.map((message) => {
        const line = [byline(message, this.everyone), when(message.createdAt, now, this.host.locale, this.host.timeZone)].filter(Boolean).join(", ");
        return el("div", { class: "message" }, el("p", { class: "muted small wrap" }, line), el("p", { class: "body wrap" }, message.body),
          message.suggestedLabel && el("p", { class: "muted small wrap suggestion" }, `Suggested label: ${message.suggestedLabel}`));
      }),
    );
  }

  private stale(thread: Thread): HTMLElement | false {
    if (!this.isStale(thread)) return false;
    return el("p", { class: "small warn" }, thread.anchor ? "Written on an earlier version, so the spot may have moved." : "Written on an earlier version.");
  }

  private actions(thread: Thread): HTMLElement {
    const canAct = this.host.canCall && Boolean(this.canvas);
    const button = (key: string, label: string, onclick: () => void, kind = "") => el("button", { type: "button", class: kind, key, disabled: Boolean(this.busy), onclick }, label);
    return el(
      "div",
      { class: "row actions" },
      this.host.chat && button("add", "Add to message", () => void this.addToMessage(thread), "primary"),
      canAct && thread.canResolve && button("resolve", "Resolve", () => void this.resolve(thread)),
      canAct && this.data.canComment && button("reply", "Reply", () => this.openReply(thread)),
    );
  }

  // Not a form: a chat app's sandbox may block forms, submit events included.
  private replyBox(thread: Thread, reply: Reply): HTMLElement {
    const name = personName(thread.messages[0]!.author, this.everyone);
    const field = (key: string, label: string, placeholder: string, part: keyof Reply) => {
      const input = el("input", {
        type: "text",
        key,
        "aria-label": label,
        placeholder,
        autocomplete: "off",
        readonly: Boolean(this.busy),
        oninput: () => { reply[part] = input.value; },
        onkeydown: (event) => {
          const { key, isComposing } = event as KeyboardEvent;
          if (this.busy || isComposing) return;
          if (key === "Escape") this.closeReply(thread);
          if (key === "Enter") void this.post(thread);
        },
      });
      input.value = reply[part];
      return input;
    };
    return el(
      "div",
      { class: "row actions reply-box" },
      field("text", "Reply", `Reply to ${name}`, "body"),
      el("label", { class: "suggestion-field" },
        el("span", { class: "muted small" }, "Suggested label (optional)"),
        field("suggested-label", "Suggested label (optional)", "e.g. Needs review", "suggestedLabel")),
      el("button", { type: "button", key: "post", disabled: Boolean(this.busy), onclick: () => void this.post(thread) }, "Post reply"),
      el("button", { type: "button", class: "plain", key: "cancel", disabled: Boolean(this.busy), onclick: () => this.closeReply(thread) }, "Cancel"),
    );
  }

  private status(): HTMLElement | false {
    const text = this.busy || this.note;
    if (!text) return false;
    const undo = this.resolved && !this.busy && el("button", { type: "button", class: "plain", key: "undo", onclick: () => void this.reopen() }, "Undo");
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
    this.resolved = null;
    this.reads++; // An answer still on its way was read before this change.
    this.busy = busy;
    announce(busy);
    this.draw();
  }

  private go(by: number): void {
    const { length } = this.data.threads;
    this.current = (this.current + by + length) % length;
    this.resolved = null;
    this.say("");
    this.draw();
  }

  private openReply(thread: Thread): void {
    this.replies.set(thread.id, { body: "", suggestedLabel: "" });
    this.resolved = null;
    this.say("");
    this.draw("text");
  }

  private closeReply(thread: Thread): void {
    this.replies.delete(thread.id);
    this.say("");
    this.draw("reply");
  }

  private async findQuote(thread: Thread): Promise<void> {
    // One file call at a time is all a person gets, and reading comments is one.
    if (this.opening || !thread.anchor || this.quotes.has(thread.id) || this.isStale(thread) || !this.host.canCall || !this.canvas) return;
    this.quotes.set(thread.id, "");
    const quote = await this.source.find(thread.anchor, thread.messages[0]!.version);
    if (!quote) return;
    this.quotes.set(thread.id, quote);
    if (this.data.threads[this.current]?.id === thread.id) this.draw();
  }

  private async addToMessage(thread: Thread): Promise<void> {
    const text = chatText(this.canvas, thread, this.quotes.get(thread.id) ?? "", this.everyone);
    const together = this.host.chat === "context";
    this.start("Adding…");
    this.chosen.set(thread.id, text);
    // A context update replaces the one before it, so send all that were added.
    const taken = await this.host.toChat(together ? [...this.chosen.values()].join("\n\n") : text);
    if (!taken) {
      this.chosen.delete(thread.id);
      this.say("The chat app didn't take the comment.", true);
    } else if (together) {
      const count = this.chosen.size;
      this.say(count === 1 ? "Comment added. It goes along with your next message." : `${count} comments added. They go along with your next message.`);
    } else {
      this.say("Comment handed to the chat.");
    }
    this.draw();
  }

  private async resolve(thread: Thread): Promise<void> {
    this.start("Resolving…");
    const outcome = await this.host.write("resolve_comment", { id: this.canvas, thread_id: thread.id });
    if (outcome.state !== "done") return this.failed(outcome, "resolve");
    this.data.threads = this.data.threads.filter((other) => other.id !== thread.id);
    this.current = Math.min(this.current, Math.max(0, this.data.threads.length - 1));
    this.resolved = thread.id;
    this.say("Resolved.");
    this.draw("undo"); // Not the next comment's Resolve, or a second Enter would resolve that too.
  }

  private async reopen(): Promise<void> {
    const id = this.resolved!;
    this.start("Reopening…");
    const outcome = await this.host.write("reopen_comment", { id: this.canvas, thread_id: id });
    if (outcome.state !== "done") return this.failed(outcome, "reopen");
    await this.refresh(id);
    this.say("Reopened.");
    this.draw("resolve");
  }

  private async post(thread: Thread): Promise<void> {
    const draft = this.replies.get(thread.id);
    const body = draft?.body.trim();
    if (!draft || !body || this.busy) return;
    if (new TextEncoder().encode(body).length > MAX_REPLY_BYTES) {
      this.say("That reply is too long. The limit is 8 KB.", true);
      return this.draw();
    }
    const label = draft.suggestedLabel.replace(/^\p{White_Space}+|\p{White_Space}+$/gu, "");
    if (/\p{Cc}/u.test(draft.suggestedLabel) || [...label].length > 48) {
      this.say("Suggested labels can have at most 48 characters and no control characters.", true);
      return this.draw("suggested-label");
    }
    this.start("Posting…");
    const outcome = await this.host.write("post_comment", {
      id: this.canvas, version: this.data.version, thread_id: thread.id, body,
      ...(label ? { suggested_label: label } : {}),
    });
    if (outcome.state !== "done") return this.failed(outcome, "reply");
    this.replies.delete(thread.id);
    // Read it back rather than guess how the hub attributes it.
    const read = await this.refresh(thread.id);
    this.say(read ? "Reply posted." : "Reply posted. Couldn't load the latest comments.");
    this.draw("reply");
    const messages = root.querySelector(".messages");
    messages?.scrollTo({ top: messages.scrollHeight });
  }

  /** Reads the open threads again and stays on the given thread, if it is still open. */
  private async refresh(id: string | undefined, wanted = () => true): Promise<boolean> {
    const turn = ++this.reads;
    await this.reading;
    const reading = this.host.read("list_comments", { id: this.canvas, open_only: true });
    this.reading = reading;
    const outcome = await reading;
    if (turn !== this.reads || !wanted()) return false;
    const data = outcome.state === "done" ? parseComments(outcome.result) : null;
    this.old = !data;
    this.gone = outcome.state === "refused" && isMissing(outcome.message);
    if (!data) return false;
    if (data.version !== this.data.version) this.quotes.clear();
    this.data = data;
    const at = data.threads.findIndex((thread) => thread.id === id);
    this.current = at >= 0 ? at : Math.min(this.current, Math.max(0, data.threads.length - 1));
    return true;
  }

  /**
   * After a change that didn't work, show how things stand now, so nobody acts
   * on an old picture. The text of a reply stays in its box.
   */
  private async failed(outcome: Exclude<Outcome, { state: "done" }>, action: "reply" | "resolve" | "reopen"): Promise<void> {
    const read = await this.refresh(this.data.threads[this.current]?.id);
    const now = read ? " This is how the comments stand now." : "";
    const status = /^hub responded (\d{3})/.exec(outcome.message)?.[1];
    if (outcome.state === "unknown") this.say(`No confirmation came back, so check before you try again.${now}`, true);
    else if (status === "409") this.say(action === "reply" ? "The page or this comment changed in the meantime. Look again, then post." : `This comment changed in the meantime.${now}`, true);
    else if (status === "403") this.say(`You may not ${action === "reply" ? "reply" : `${action} this comment`} here.`, true);
    else if (status === "404") this.say(`That comment is gone.${now}`, true);
    else if (status === "413") this.say("This page has no room for more comments.", true);
    else this.say(`That didn't work.${now}`, true);
    this.draw();
  }
}

startApp({
  name: "scrim comments",
  root,
  subject: "the comments",
  show(result: CallToolResult, args, host) {
    const data = parseComments(result);
    if (!data) throw new Error("not a comments result");
    const view = new View(typeof args.id === "string" ? args.id : "", host, data);
    view.draw();
    void view.freshen();
  },
});
