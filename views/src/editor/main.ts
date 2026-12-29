/**
 * The markdown editor. The canvas shell opens this page in a sandboxed frame of
 * its own and hands it one end of a channel (edit.html.tmpl). Through that this
 * page can do two things to one file: read it and save it.
 */
import { CrepeBuilder } from "@milkdown/crepe/builder";
import { blockEdit } from "@milkdown/crepe/feature/block-edit";
import { cursor } from "@milkdown/crepe/feature/cursor";
import { imageBlock } from "@milkdown/crepe/feature/image-block";
import { linkTooltip } from "@milkdown/crepe/feature/link-tooltip";
import { listItem } from "@milkdown/crepe/feature/list-item";
import { placeholder } from "@milkdown/crepe/feature/placeholder";
import { table } from "@milkdown/crepe/feature/table";
import { toolbar } from "@milkdown/crepe/feature/toolbar";
import { topBar, type TopBarFeatureConfig } from "@milkdown/crepe/feature/top-bar";
import { documentSerializerCtx, editorViewCtx, markdownSourceKey, parserCtx, sourceParserCtx } from "@milkdown/kit/core";
import type { Ctx } from "@milkdown/kit/ctx";
import { redo, redoDepth, undo, undoDepth } from "@milkdown/kit/prose/history";
import type { Node } from "@milkdown/kit/prose/model";
import { Plugin, type Command, type EditorState } from "@milkdown/kit/prose/state";
import { $prose } from "@milkdown/kit/utils";
import "@milkdown/crepe/theme/common/reset.css";
import "@milkdown/crepe/theme/common/prosemirror.css";
import "@milkdown/crepe/theme/common/block-edit.css";
import "@milkdown/crepe/theme/common/cursor.css";
import "@milkdown/crepe/theme/common/footnote.css";
import "@milkdown/crepe/theme/common/image-block.css";
import "@milkdown/crepe/theme/common/link-tooltip.css";
import "@milkdown/crepe/theme/common/list-item.css";
import "@milkdown/crepe/theme/common/placeholder.css";
import "@milkdown/crepe/theme/common/table.css";
import "@milkdown/crepe/theme/common/toolbar.css";
import "@milkdown/crepe/theme/common/top-bar.css";
import "@milkdown/crepe/theme/frame.css";
import "./style.css";
import { el } from "../shared/dom.ts";
import { carry } from "./carry.ts";
import { decode, splitFront, type Decoded } from "./file.ts";
import { merge } from "./merge.ts";
import { restore } from "./restore.ts";
import { Sync, type Doc, type Reply, type State } from "./sync.ts";
import { Writer, type Tools } from "./write.ts";

const root = document.getElementById("root")!;
const notice = document.getElementById("notice")!;

// ---- The channel to the shell

let port: MessagePort;
let asked = 0;
const waiting = new Map<number, (reply: { status: number; version?: string; bytes?: ArrayBuffer }) => void>();

const ask = (op: "read" | "save", more: { bytes?: ArrayBuffer; version?: string } = {}) =>
  new Promise<{ status: number; version?: string; bytes?: ArrayBuffer }>((resolve) => {
    waiting.set(++asked, resolve);
    port.postMessage({ op, id: asked, ...more });
  });

addEventListener("message", (event) => {
  if (event.source !== parent || event.data?.scrim !== "edit" || !event.ports[0] || port) return;
  port = event.ports[0];
  port.onmessage = ({ data }) => {
    if (data.op === "reply") {
      waiting.get(data.id)?.(data);
      waiting.delete(data.id);
    } else if (data.op === "changed") sync?.changed();
    else if (data.op === "finish") void sync?.flush().then(() => port.postMessage({ op: "finished", saved: !sync!.dirty }));
  };
  if (event.data.time) {
    timeKeys();
    tellActive();
  }
  start(String(event.data.base)).catch((error: unknown) => {
    console.error(error);
    port.postMessage({ op: "failed", why: "The editor didn't open. Refresh the page and try again." });
  });
});
parent.postMessage({ scrim: "editor" }, "*");

/**
 * Tells the shell how long a key takes to show, on a hub that measures it. One
 * key a second at most, and never which key.
 */
function timeKeys(): void {
  let next = 0;
  const time = ({ timeStamp }: KeyboardEvent) => {
    if (timeStamp < next) return;
    next = timeStamp + 1000;
    // The frame is drawn between the two.
    requestAnimationFrame(() => setTimeout(() => port.postMessage({ op: "key", ms: performance.now() - timeStamp })));
  };
  addEventListener("keydown", time, true);
}

/** Tells the shell that somebody scrolls or points here, which it can't see. */
function tellActive(): void {
  let next = 0;
  const tell = ({ timeStamp }: Event) => {
    if (timeStamp < next) return;
    next = timeStamp + 1000;
    port.postMessage({ op: "active" });
  };
  for (const type of ["pointermove", "wheel", "touchmove"]) addEventListener(type, tell, { capture: true, passive: true });
}

// ---- Opening

let sync: Sync | undefined;

async function start(base: string): Promise<void> {
  const first = await ask("read");
  let file: Decoded | null = first.status === 200 && first.bytes ? decode(first.bytes) : null;
  if (!file || first.version === undefined) {
    port.postMessage({ op: "failed", why: first.status === 200 ? "This file isn't plain text, so it can't be edited here." : why(first.status) });
    return;
  }
  const doc = await show(file.text, base, () => {
    sync?.edited();
    draft(true);
  });
  focus = doc.focus;
  const hub = {
    async read(): Promise<Reply> {
      const { status, version, bytes } = await ask("read").finally(() => draft());
      if (status !== 200 || !bytes) return { status };
      const found = decode(bytes);
      if (found) file = found;
      return { status, version, text: found?.text ?? null };
    },
    save(text: string, version: string): Promise<Reply> {
      const bytes = file!.encode(text).buffer;
      return ask("save", { bytes, version }).finally(() => draft());
    },
  };
  sync = new Sync(doc, hub, { text: file.text, version: first.version }, tell);

  // What is still to be saved goes to the shell soon after it is typed, so
  // that it can be sent off when the page is closed before the next save. It
  // names the version to save over, so an answer from the hub renews it.
  // Mostly only the paragraph that is typed in has to be written out. When it
  // has to be the whole document, that can take long enough to feel: then it
  // waits for a pause in the typing, and only for that: an answer from the hub
  // doesn't put it off.
  let due: ReturnType<typeof setTimeout> | undefined;
  let slow = false;
  draft = (typed = false) => {
    if (due && !(slow && typed)) return;
    clearTimeout(due);
    due = setTimeout(
      () => {
        due = undefined;
        const from = performance.now();
        const left = sync!.unsaved();
        slow = performance.now() - from > SLOW_MS;
        port.postMessage({ op: "draft", draft: left && { bytes: file!.encode(left.text).buffer, version: left.version } });
      },
      slow ? DRAFT_SLOW_MS : DRAFT_MS,
    );
  };
  port.postMessage({ op: "ready" });
  addEventListener("online", () => void sync!.flush());
  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState === "hidden") void sync!.flush();
  });
  addEventListener("keydown", (event) => {
    if (!(event.ctrlKey || event.metaKey) || event.key.toLowerCase() !== "s") return;
    event.preventDefault();
    void sync!.flush();
  });
}

let draft = (_typed?: boolean) => {};
let focus = () => {};
const DRAFT_MS = 150;
const DRAFT_SLOW_MS = 500;
const SLOW_MS = 30;

// ---- The document

type TopBarBuilder = Parameters<NonNullable<TopBarFeatureConfig["buildTopBar"]>>[0];

// One row of buttons, short enough for a phone. The rest is in the menu that
// typing / opens.
const BUTTONS = matchMedia("(max-width: 600px)").matches
  ? ["heading-selector", "bold", "bullet-list", "task-list"]
  : ["heading-selector", "bold", "italic", "bullet-list", "ordered-list", "task-list", "link", "table", "hr"];

const icon = (paths: string) =>
  `<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" style="fill:none">${paths}</svg>`;

function buttons(bar: TopBarBuilder): void {
  const all = bar.build();
  for (const group of all) group.items = group.items.filter((item) => BUTTONS.includes(item.key));
  const step = (label: string, paths: string, command: Command, depth: (state: EditorState) => number) => ({
    icon: icon(paths),
    label,
    active: () => false,
    disabled: (ctx: Ctx) => !depth(ctx.get(editorViewCtx).state),
    onRun: (ctx: Ctx) => {
      const view = ctx.get(editorViewCtx);
      command(view.state, view.dispatch);
    },
  });
  bar
    .addGroup("history", "Undo")
    .addItem("undo", step("Undo", '<path d="M8 5 4 9l4 4"/><path d="M4 9h10a5.5 5.5 0 0 1 0 11h-3"/>', undo, undoDepth))
    .addItem("redo", step("Redo", '<path d="m16 5 4 4-4 4"/><path d="M20 9H10a5.5 5.5 0 0 0 0 11h3"/>', redo, redoDepth));
  all.unshift(all.pop()!);
}

async function show(text: string, base: string, edited: () => void): Promise<Doc & { focus(): void }> {
  let front = splitFront(text);
  const settings = el("textarea", { spellcheck: false, "aria-label": "Front matter" });
  const box = el("details", { class: "front" }, el("summary", {}, "Front matter"), settings);
  const showFront = () => {
    box.hidden = !front.open;
    if (settings.value !== front.settings) {
      const place = follow(settings.value, front.settings);
      const [from, to] = [place(settings.selectionStart), place(settings.selectionEnd)];
      settings.value = front.settings;
      settings.setSelectionRange(from, to);
    }
    settings.rows = front.settings.split("\n").length;
  };
  settings.addEventListener("input", () => {
    front.settings = settings.value;
    settings.rows = settings.value.split("\n").length;
    edited();
  });
  let composing = false;
  settings.addEventListener("compositionstart", () => (composing = true));
  settings.addEventListener("compositionend", () => (composing = false));
  showFront();
  root.append(box);

  const crepe = new CrepeBuilder({ root, defaultValue: front.body, preserveSource: true, ariaLabel: "Document" })
    .addFeature(listItem)
    .addFeature(linkTooltip)
    .addFeature(cursor)
    // Images are shown from the canvas. Adding one is not possible yet, so
    // nothing offers it.
    .addFeature(imageBlock, { proxyDomURL: (src) => address(src, base), onUpload: async () => "", resizable: false })
    .addFeature(blockEdit, { advancedGroup: { image: null } })
    .addFeature(toolbar)
    .addFeature(placeholder, { text: "Write something" })
    .addFeature(table, { selectCellOnClick: false }) // or the next key would replace the cell
    .addFeature(topBar, { buildTopBar: buttons });
  crepe.editor.use(
    $prose(
      () =>
        new Plugin({
          view: () => ({
            update: (view, before) => {
              if (!showing && !before.doc.eq(view.state.doc)) edited();
            },
          }),
        }),
    ),
  );
  let showing = true;
  await crepe.create();
  showing = false;

  const noFiles = (event: DragEvent | ClipboardEvent) => {
    const data = "clipboardData" in event ? event.clipboardData : event.dataTransfer;
    if (!data?.files.length || data.types.includes("text/html")) return;
    event.preventDefault();
    event.stopPropagation();
  };
  root.addEventListener("paste", noFiles, true);
  root.addEventListener("drop", noFiles, true);

  const { ctx } = crepe.editor;
  const view = () => ctx.get(editorViewCtx);
  // Front matter that ends the file needs a line of its own before any text.
  const gap = () => {
    const { content, firstChild } = view().state.doc;
    const blank = content.size === 2 && firstChild?.type.name === "paragraph";
    return front.close && !front.close.endsWith("\n") && !blank ? "\n\n" : "";
  };
  const head = () => front.open + front.settings + front.close + gap();
  const tools: Tools = {
    parse(text) {
      try {
        return ctx.get(sourceParserCtx)(text).source;
      } catch {
        return null;
      }
    },
    serialize: (doc, source) => ctx.get(documentSerializerCtx)(doc, source && { current: source, previous: null }),
  };
  const same = (a: string, b: string) => {
    const [one, other] = [tools.parse(a), tools.parse(b)];
    return !!one && !!other && one.doc.eq(other.doc);
  };
  const whole = (top: string, state: EditorState) => top + ctx.get(documentSerializerCtx)(state.doc, markdownSourceKey.getState(state));

  const open = (text: string) => {
    const [top, { state }] = [head(), view()];
    const source = markdownSourceKey.getState(state)?.current;
    let untouched: string | undefined;
    return {
      text,
      // The editor may write a few things its own way (a trailing space, a
      // different bullet). Comparing with how it wrote the file untouched
      // leaves only what the person changed.
      untouched: () => (untouched ??= whole(top, state)),
      writer: source?.source === front.body ? new Writer(tools, state.doc, source) : null,
    };
  };
  let opened = open(text);
  let last: { doc: Node; head: string; text: string } | null = null;

  const read = () => {
    const { state } = view();
    const top = head();
    if (last?.doc === state.doc && last.head === top) return last.text;
    const body = opened.writer?.write(state.doc) ?? null;
    let text = body === null ? opened.text : top + body;
    if (body === null) {
      const now = whole(top, state);
      if (now !== opened.untouched()) {
        text = merge(opened.untouched(), now, opened.text).text;
        if (text.startsWith(top)) text = top + restore(splitFront(opened.text, !!front.open).body, text.slice(top.length), same);
      }
    }
    last = { doc: state.doc, head: top, text };
    return text;
  };

  return {
    read,
    show(next) {
      const now = read().slice(head().length);
      showing = true;
      try {
        front = splitFront(next, !!front.open);
        showFront();
        replace(ctx, now, front.body);
      } finally {
        showing = false;
      }
      opened = open(next);
      last = null;
    },
    busy: () => composing || view().composing,
    focus: () => view().focus(),
  };
}

/** Changes the document from one text to another, around what is being typed. */
function replace(ctx: Ctx, from: string, to: string): void {
  const view = ctx.get(editorViewCtx);
  const { doc, source } = ctx.get(sourceParserCtx)(to);
  const tr = carry(view.state, ctx.get(parserCtx)(from), doc);
  view.dispatch(tr.setMeta(markdownSourceKey, { source }).setMeta("addToHistory", false));
}

/** Where a place in one text is in another, when one stretch of it changed. */
function follow(from: string, to: string): (at: number) => number {
  let start = 0;
  while (start < from.length && from[start] === to[start]) start++;
  let end = 0;
  while (end < Math.min(from.length, to.length) - start && from.at(-1 - end) === to.at(-1 - end)) end++;
  return (at) => (at <= start ? at : at >= from.length - end ? at + to.length - from.length : Math.min(at, to.length - end));
}

/** Where an image in the document is: its address is relative to the file. */
function address(src: string, base: string): string {
  try {
    return new URL(src, base).href;
  } catch {
    return src;
  }
}

// ---- How saving goes

function tell(state: State): void {
  port.postMessage({ op: "state", state: state.kind });
  draft();
  notice.hidden = state.kind !== "clash" && state.kind !== "stopped";
  if (state.kind === "stopped") notice.replaceChildren(el("p", {}, why(state.status)));
  if (state.kind !== "clash") return;
  const { clashes } = state;
  notice.replaceChildren(
    el("p", {}, el("strong", {}, "Someone else changed the same lines."), " Nothing is saved until you pick which to keep. Everything else you both changed is kept."),
    ...clashes.slice(0, 3).map((clash) => el("div", { class: "clash" }, side("Yours", clash.mine), side("Theirs", clash.theirs))),
    ...(clashes.length > 3 ? [el("p", {}, `And ${clashes.length - 3} more.`)] : []),
    el(
      "div",
      { class: "choice" },
      el("button", { type: "button", onclick: () => settle("mine") }, "Keep mine"),
      el("button", { type: "button", onclick: () => settle("theirs") }, "Use theirs"),
    ),
  );
}

function settle(prefer: "mine" | "theirs"): void {
  sync!.settle(prefer);
  if (notice.hidden) focus();
}

const side = (name: string, text: string) => el("div", {}, el("span", {}, name), el("pre", {}, text || "(removed)"));

function why(status: number): string {
  switch (status) {
    case 401:
      return "You're signed out, so this isn't being saved. Sign in to scrim in another tab, then change something here to save again.";
    case 403:
      return "You can't edit this canvas any more. Copy what you want to keep before you leave.";
    case 404:
      return "This file isn't on the canvas any more. Copy what you want to keep before you leave.";
    case 413:
      return "This file is too large to save. Make it shorter to save it.";
    case 415:
      return "Someone replaced this file with one that isn't plain text. Copy what you want to keep before you leave.";
    default:
      return "Your changes can't be saved right now. Copy what you want to keep before you leave.";
  }
}
