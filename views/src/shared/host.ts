/**
 * The connection to the chat app (the "host") that shows a view: theme, tool
 * calls and handing something to the chat. Every app starts with startApp.
 */
import "./no-eval.ts"; // first
import {
  App,
  applyDocumentTheme,
  applyHostFonts,
  applyHostStyleVariables,
  type McpUiHostContext,
} from "@modelcontextprotocol/ext-apps";
import type { CallToolResult } from "@modelcontextprotocol/client";
import { el, paint } from "./dom.ts";
import { whyNot } from "./words.ts";
import "./base.css";

export type { CallToolResult };

/**
 * What came of a tool call. "refused" means the server answered with an error,
 * so nothing was done. "unknown" means no answer arrived: the person may have
 * declined it, or the call may have worked and its answer got lost.
 */
export type Outcome = { state: "done"; result: CallToolResult } | { state: "refused" | "unknown"; message: string };

export interface Host {
  /** Whether the host passes tool calls on to scrim. */
  readonly canCall: boolean;
  /** Runs a read-only tool. */
  read(tool: string, args: Record<string, unknown>): Promise<Outcome>;
  /** Runs a tool that changes something. The host may ask the person first, so it waits for minutes. */
  write(tool: string, args: Record<string, unknown>): Promise<Outcome>;
  /**
   * How text can reach the chat: "context" goes along with the person's next
   * message, "message" hands it to the host as a message, and null means the
   * host takes neither, so offer nothing.
   */
  readonly chat: "context" | "message" | null;
  /** Whether the host opens web pages. If not, show the address instead. */
  readonly canOpen: boolean;
  /** Has the host open a web page, which it may ask the person about. False when it didn't. */
  open(url: string): Promise<boolean>;
  /** Hands text to the chat. With "context" it replaces what was handed over before. */
  toChat(text: string): Promise<boolean>;
  readonly locale: string | undefined;
  readonly timeZone: string | undefined;
}

export interface AppOptions {
  name: string;
  root: HTMLElement;
  /** What the app was asked to show, e.g. "the comments", for its error text. */
  subject: string;
  /** Draws the result of the call that opened the app. args are that call's arguments. */
  show(result: CallToolResult, args: Record<string, unknown>, host: Host): void;
}

export function textOf(result: CallToolResult): string {
  for (const block of result.content ?? []) if (block.type === "text") return block.text;
  return "";
}

function applyContext(context: McpUiHostContext): void {
  try {
    if (context.theme) applyDocumentTheme(context.theme);
    if (context.styles?.variables) applyHostStyleVariables(context.styles.variables);
    if (context.styles?.css?.fonts) applyHostFonts(context.styles.css.fonts);
    const style = document.documentElement.style;
    for (const [side, px] of Object.entries(context.safeAreaInsets ?? {})) style.setProperty(`--safe-${side}`, `${px}px`);
    const size = context.containerDimensions;
    if (size) {
      const height = "height" in size ? size.height : size.maxHeight;
      if (height) style.setProperty("--host-height", `${height}px`);
      else style.removeProperty("--host-height");
    }
  } catch (error) {
    console.error("could not apply the host's theme", error); // Never a reason to show nothing.
  }
}

export function startApp({ name, root, subject, show }: AppOptions): void {
  const app = new App({ name, version: "1.0.0" });
  let args: Record<string, unknown> = {};

  const problem = (title: string, detail?: string) => paint(root, [el("p", {}, title), detail ? el("p", { class: "muted small wrap" }, detail) : null]);

  const call = async (tool: string, toolArgs: Record<string, unknown>, timeout: number): Promise<Outcome> => {
    try {
      const result = await app.callServerTool({ name: tool, arguments: toolArgs }, { timeout });
      return result.isError ? { state: "refused", message: textOf(result) } : { state: "done", result };
    } catch (error) {
      return { state: "unknown", message: error instanceof Error ? error.message : String(error) };
    }
  };

  const host: Host = {
    get canCall() {
      return Boolean(app.getHostCapabilities()?.serverTools);
    },
    read: (tool, toolArgs) => call(tool, toolArgs, 30_000),
    write: (tool, toolArgs) => call(tool, toolArgs, 10 * 60_000),
    get chat() {
      const can = app.getHostCapabilities();
      return can?.updateModelContext ? "context" : can?.message ? "message" : null;
    },
    get canOpen() {
      return Boolean(app.getHostCapabilities()?.openLinks);
    },
    async open(url) {
      try {
        return !(await app.openLink({ url })).isError;
      } catch {
        return false;
      }
    },
    async toChat(text) {
      const content = [{ type: "text" as const, text }];
      try {
        if (host.chat === "context") {
          await app.updateModelContext({ content });
          return true;
        }
        return !(await app.sendMessage({ role: "user", content })).isError;
      } catch {
        return false;
      }
    },
    get locale() {
      return app.getHostContext()?.locale;
    },
    get timeZone() {
      return app.getHostContext()?.timeZone;
    },
  };

  // All handlers go in before connect, or an early result would be lost.
  app.ontoolinput = (params) => {
    args = params.arguments ?? {};
  };
  app.ontoolresult = (result) => {
    if (result.isError) return problem(whyNot(textOf(result), subject));
    try {
      show(result, args, host);
    } catch (error) {
      console.error(error);
      problem(`Couldn't show ${subject}.`, "The answer wasn't in the expected form.");
    }
  };
  app.ontoolcancelled = () => problem("This was stopped before it finished.");
  app.onhostcontextchanged = applyContext;
  app.onerror = (error) => console.error(error);
  app.onteardown = async () => ({});

  app.connect().then(
    () => applyContext(app.getHostContext() ?? {}),
    () => problem(`Couldn't load ${subject}.`, "The chat app didn't answer."),
  );
}
