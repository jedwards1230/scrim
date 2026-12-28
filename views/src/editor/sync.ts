import { builtOn, merge, type Clash } from "./merge.ts";

/** The open document, as the text of its file. */
export interface Doc {
  read(): string;
  /** Shows another version of the text, leaving the cursor and the undo steps alone. */
  show(text: string): void;
  /** In the middle of something that a change from outside would break, such as composing a character. */
  busy(): boolean;
}

export interface Reply {
  /** The HTTP status, or 0 when no answer came. */
  status: number;
  version?: string;
  /** What a read found. Null when it is not text. */
  text?: string | null;
}

export interface Hub {
  read(): Promise<Reply>;
  save(text: string, version: string): Promise<Reply>;
}

export type State =
  | { kind: "saved" | "saving" | "retrying" }
  | { kind: "clash"; clashes: Clash[] }
  /** Saving can't go on. Tried again at the next change. */
  | { kind: "stopped"; status: number };

const QUIET_MS = 800; // how long after the last change to save
const LONGEST_MS = 5000; // while somebody keeps typing
const BUSY_MS = 100;
const RETRY_MIN_MS = 1000;
const RETRY_MAX_MS = 30000;

/**
 * Keeps the hub's file and the open document the same: saves what is typed,
 * takes in what others change, and never writes over a version it hasn't read.
 */
export class Sync {
  /** The file as last read or saved here. What the document is compared with. */
  #known: { text: string; version: string };
  /** The hub may hold another version by now. */
  #stale = false;
  /** Saves over the known version that got no answer. One may have been made, or still be. */
  readonly #unanswered = new Set<string>();
  /** The file hasn't been read since a save got no answer. */
  #doubt = false;
  /** The version whose changes clash with the document's. */
  #theirs: { text: string; version: string } | null = null;
  #timer: ReturnType<typeof setTimeout> | undefined;
  #firstChange = 0;
  #retryMs = 0;
  #running: Promise<void> | null = null;
  #state: State = { kind: "saved" };
  readonly #doc: Doc;
  readonly #hub: Hub;
  readonly #tell: (state: State) => void;

  constructor(doc: Doc, hub: Hub, opened: { text: string; version: string }, tell: (state: State) => void) {
    this.#doc = doc;
    this.#hub = hub;
    this.#known = opened;
    this.#tell = tell;
  }

  get state(): State {
    return this.#state;
  }

  /**
   * What isn't saved yet, for the page to send if it is closed right now. If the
   * hub holds another version by then, it refuses this one.
   */
  unsaved(): { text: string; version: string } | null {
    const text = this.#doc.read();
    if (this.#theirs || text === this.#known.text) return null;
    return { text, version: this.#known.version };
  }

  /** Whether closing now could lose something, a clash or an undone save among them. */
  get dirty(): boolean {
    return this.#theirs !== null || this.#doc.read() !== this.#known.text || this.#doubt;
  }

  /** The person changed the document. */
  edited(): void {
    if (this.#state.kind === "clash") return this.#in(QUIET_MS); // it may be another clash now
    if (this.#state.kind === "saved") this.#set({ kind: "saving" });
    const now = Date.now();
    this.#firstChange ||= now;
    if (this.#state.kind !== "retrying") this.#in(Math.max(0, Math.min(QUIET_MS, this.#firstChange + LONGEST_MS - now)));
  }

  /** The canvas changed on the hub, perhaps by a save from here. */
  changed(): void {
    this.#stale = true;
    this.#in(0);
  }

  /** Saves now. Resolves when there is nothing left to do, or nothing that can be done. */
  async flush(): Promise<State> {
    for (;;) {
      clearTimeout(this.#timer);
      await this.#run();
      if (this.#state.kind !== "saving") return this.#state;
      await new Promise((resolve) => setTimeout(resolve, BUSY_MS));
    }
  }

  /** Settles the clash that is shown with one side's lines. */
  settle(prefer: "mine" | "theirs"): void {
    if (!this.#theirs) return;
    const mine = this.#doc.read();
    const { text, clashes } = merge(this.#known.text, mine, this.#theirs.text, prefer);
    // Something typed a moment ago clashes too: that is for the person to see first.
    if (!this.#shows(clashes)) return this.#set({ kind: "clash", clashes });
    this.#known = this.#theirs;
    this.#theirs = null;
    if (text !== mine) this.#doc.show(text);
    this.#set({ kind: "saving" });
    this.#in(0);
  }

  #set(state: State): void {
    if (state.kind === "clash" ? this.#shows(state.clashes) : state.kind === this.#state.kind && state.kind !== "stopped") return;
    this.#state = state;
    this.#tell(state);
  }

  #shows(clashes: Clash[]): boolean {
    return this.#state.kind === "clash" && JSON.stringify(this.#state.clashes) === JSON.stringify(clashes);
  }

  #in(ms: number): void {
    clearTimeout(this.#timer);
    this.#timer = setTimeout(() => void this.#run(), ms);
  }

  /** One at a time: a call during a run waits for it, then runs again. */
  async #run(): Promise<void> {
    while (this.#running) await this.#running;
    this.#running = this.#work().finally(() => (this.#running = null));
    await this.#running;
  }

  async #work(): Promise<void> {
    for (;;) {
      if (this.#stale) {
        this.#stale = false;
        const reply = await this.#hub.read();
        if (reply.status !== 200 || reply.version === undefined || typeof reply.text !== "string") {
          this.#stale = true;
          return this.#failed(reply.status === 200 ? 415 : reply.status);
        }
        if (this.#doc.busy()) {
          this.#stale = true;
          return this.#in(BUSY_MS);
        }
        this.#take({ text: reply.text, version: reply.version });
      } else if (this.#theirs) {
        if (this.#doc.busy()) return this.#in(BUSY_MS);
        this.#take(this.#theirs);
      }
      if (this.#theirs) return;

      const text = this.#doc.read();
      this.#firstChange = 0;
      if (text === this.#known.text) {
        this.#retryMs = 0;
        return this.#set({ kind: "saved" });
      }
      if (this.#state.kind === "saved") this.#set({ kind: "saving" });
      const reply = await this.#hub.save(text, this.#known.version);
      if (reply.status >= 200 && reply.status < 300 && reply.version !== undefined) {
        this.#known = { text, version: reply.version };
        this.#unanswered.clear();
        this.#doubt = false;
        this.#retryMs = 0;
        // What was typed meanwhile waits for its own pause.
        if (this.#doc.read() !== text) {
          this.#set({ kind: "saving" });
          return this.#in(QUIET_MS);
        }
        continue;
      }
      // Somebody else was first, or no answer came and the save may have landed.
      this.#stale = true;
      if (unanswered(reply.status)) {
        this.#unanswered.add(text);
        this.#doubt = true;
      }
      if (reply.status !== 409) return this.#failed(reply.status);
    }
  }

  /** Takes in the version the hub holds now. */
  #take(theirs: { text: string; version: string }): void {
    this.#doubt = false;
    const mine = this.#doc.read();
    if (theirs.version !== this.#known.version) {
      if (this.#unanswered.has(theirs.text)) this.#known = theirs; // it was made
      else {
        // It was made, and somebody has gone on from there since.
        const made = [...this.#unanswered].reverse().find((text) => builtOn(this.#known.text, text, theirs.text));
        if (made !== undefined) this.#known = { ...this.#known, text: made };
      }
      this.#unanswered.clear();
    }
    const { text, clashes } = merge(this.#known.text, mine, theirs.text);
    if (clashes.length) {
      this.#theirs = theirs;
      return this.#set({ kind: "clash", clashes });
    }
    this.#theirs = null;
    this.#known = theirs;
    if (text !== mine) this.#doc.show(text);
    if (this.#state.kind === "clash") this.#set({ kind: "saving" });
  }

  #failed(status: number): void {
    if (unanswered(status)) {
      this.#retryMs = Math.min(RETRY_MAX_MS, this.#retryMs * 2 || RETRY_MIN_MS);
      this.#in(this.#retryMs);
      if (!this.#theirs) this.#set({ kind: this.dirty ? "retrying" : "saved" });
      return;
    }
    this.#firstChange = 0;
    this.#set({ kind: "stopped", status });
  }
}

/** No answer, or none about the file itself: worth asking again. */
const unanswered = (status: number) => status === 0 || status === 408 || status === 429 || status >= 500;
