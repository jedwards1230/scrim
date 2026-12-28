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
import { editorViewCtx } from "@milkdown/kit/core";
import type { Ctx } from "@milkdown/kit/ctx";
import { redo, redoDepth, undo, undoDepth } from "@milkdown/kit/prose/history";
import { Plugin, type Command, type EditorState } from "@milkdown/kit/prose/state";
import { $prose, getMarkdown, setMarkdown } from "@milkdown/kit/utils";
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
import { decode, splitFront, type Decoded } from "./file.ts";
import { merge } from "./merge.ts";
import { Sync, type Doc, type Reply, type State } from "./sync.ts";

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
    else if (data.op === "finish") void sync?.flush().then((state) => port.postMessage({ op: "finished", saved: state.kind === "saved" }));
  };
  start(String(event.data.base)).catch((error: unknown) => {
    console.error(error);
    port.postMessage({ op: "failed", why: "The editor didn't open. Refresh the page and try again." });
  });
});
parent.postMessage({ scrim: "editor" }, "*");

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
    draft();
  });
  const hub = {
    async read(): Promise<Reply> {
      const { status, version, bytes } = await ask("read").finally(draft);
      if (status !== 200 || !bytes) return { status };
      const found = decode(bytes);
      if (found) file = found;
      return { status, version, text: found?.text ?? null };
    },
    save(text: string, version: string): Promise<Reply> {
      const bytes = file!.encode(text).buffer;
      return ask("save", { bytes, version }).finally(draft);
    },
  };
  sync = new Sync(doc, hub, { text: file.text, version: first.version }, tell);

  // What is still to be saved goes to the shell soon after it is typed, so
  // that it can be sent off when the page is closed before the next save. It
  // names the version to save over, so an answer from the hub renews it.
  let due: ReturnType<typeof setTimeout> | undefined;
  draft = () => {
    due ??= setTimeout(() => {
      due = undefined;
      const left = sync!.unsaved();
      port.postMessage({ op: "draft", draft: left && { bytes: file!.encode(left.text).buffer, version: left.version } });
    }, 150);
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

let draft = () => {};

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

async function show(text: string, base: string, edited: () => void): Promise<Doc> {
  let front = splitFront(text);
  const settings = el("textarea", { spellcheck: false, "aria-label": "Front matter" });
  const box = el("details", { class: "front" }, el("summary", {}, "Front matter"), settings);
  const showFront = () => {
    box.hidden = !front.open;
    if (settings.value !== front.settings) settings.value = front.settings;
    settings.rows = front.settings.split("\n").length;
  };
  settings.addEventListener("input", () => {
    front.settings = settings.value;
    settings.rows = settings.value.split("\n").length;
    edited();
  });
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
    .addFeature(table)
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

  const written = () => front.open + front.settings + front.close + crepe.editor.action(getMarkdown());
  // The editor may write a few things its own way (a trailing space, a
  // different bullet). Comparing with how it wrote the file untouched leaves
  // only what the person changed.
  let opened = text;
  let untouched = written();
  return {
    read() {
      const now = written();
      return now === untouched ? opened : merge(untouched, now, opened).text;
    },
    show(next) {
      showing = true;
      try {
        front = splitFront(next);
        showFront();
        crepe.editor.action(setMarkdown(front.body, { addToHistory: false }));
      } finally {
        showing = false;
      }
      opened = next;
      untouched = written();
    },
    busy: () => crepe.editor.ctx.get(editorViewCtx).composing,
  };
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
      el("button", { type: "button", onclick: () => sync!.settle("mine") }, "Keep mine"),
      el("button", { type: "button", onclick: () => sync!.settle("theirs") }, "Use theirs"),
    ),
  );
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
